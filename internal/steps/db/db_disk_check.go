package db

import (
	"fmt"
	"strconv"
	"strings"

	commonos "github.com/yinstall/internal/common/os"
	"github.com/yinstall/internal/runner"
	ossteps "github.com/yinstall/internal/steps/os"
)

// stepDiskCheck 校验共享盘对各节点可见性及权限（多套 HA 下按套：套 k 盘仅在套 k 主机比对）
func stepDiskCheck() *runner.Step {
	return &runner.Step{
		Name:        "Validate Shared Disks",
		Description: "Validate YAC shared disk visibility, ownership and permissions",
		Tags:        []string{"db", "yac", "disk"},
		Optional:    true,

		PreCheck: func(ctx *runner.StepContext) error {
			isYACMode := ctx.GetParamBool("yac_mode", false)
			if !isYACMode {
				return fmt.Errorf("not in YAC mode, skipping")
			}

			systemdg := ctx.GetParamString("yac_systemdg", "")
			datadg := ctx.GetParamString("yac_datadg", "")
			if systemdg == "" || datadg == "" {
				return fmt.Errorf("yac_systemdg and yac_datadg are required")
			}
			if err := validateYACDiskGroupsExcludeDisks(ctx); err != nil {
				return err
			}

			return nil
		},

		Action: func(ctx *runner.StepContext) error {
			dbLogPhase(ctx, "plan", ctx.CurrentStepID+": Validate Shared Disks")

			allHosts := ctx.HostsToRun()
			groups := ossteps.SuiteHostsFromParams(ctx.Params, targetHostNames(allHosts))
			if len(groups) <= 1 {
				// 单套：现网行为（全局盘参、全员比对）
				return runDiskCheckForScope(ctx, allHosts, -1,
					ctx.GetParamString("yac_systemdg", ""),
					ctx.GetParamString("yac_datadg", ""),
					ctx.GetParamString("yac_archdg", ""))
			}

			// 多套 HA：按套收集/比对/改写（套 k 盘仅在套 k 主机验证；参照节点=套 k 首节点）
			for k, g := range groups {
				suiteHosts := targetHostsInSet(allHosts, g)
				if len(suiteHosts) == 0 {
					continue
				}
				ctx.Logger.Info("Suite %d/%d: validating shared disks on %d host(s)", k+1, len(groups), len(suiteHosts))
				if err := runDiskCheckForScope(ctx, suiteHosts, k,
					ossteps.SuiteParamString(ctx.Params, "yac_systemdg", k),
					ossteps.SuiteParamString(ctx.Params, "yac_datadg", k),
					ossteps.SuiteParamString(ctx.Params, "yac_archdg", k)); err != nil {
					return fmt.Errorf("suite %d: %w", k+1, err)
				}
			}
			return nil
		},

		PostCheck: func(ctx *runner.StepContext) error {
			return nil
		},
	}
}

// runDiskCheckForScope 对一组主机（同一套，或单套时的全员）执行 C-012 全流程。
// suiteIdx=-1 表示单套现网路径（写全局键）；>=0 表示多套下第 suiteIdx 套（经 UpdateSuiteDGParams 双写全局+按套键）。
func runDiskCheckForScope(ctx *runner.StepContext, hosts []runner.TargetHost, suiteIdx int, systemdgStr, datadgStr, archdgStr string) error {
	user := ctx.GetParamString("os_user", "yashan")
	group := ctx.GetParamString("os_dba_group", "YASDBA")
	expectedPerm := "666" // 期望的权限

	// 第一步：检查是否需要多路径映射
	needMultipath := ctx.GetParamBool("yac_need_multipath", false)

	// 存储每个节点的磁盘到多路径设备的映射
	type DiskMapping struct {
		OriginalDisk  string
		MultipathDisk string
		WWID          string
	}

	// 每个节点的映射：host -> (原始磁盘 -> 多路径设备)
	nodeMappings := make(map[string]map[string]DiskMapping)

	// 收集所有原始磁盘
	var allDisks []string
	for _, dgStr := range []string{systemdgStr, datadgStr, archdgStr} {
		allDisks = append(allDisks, DiskPathListFromYACDG(dgStr)...)
	}

	skipPathRewrite := !needMultipath && AllDiskPathsUnderYfs(allDisks)
	if skipPathRewrite {
		ctx.Logger.Info("All disks under /dev/yfs/ and multipath not required; skipping mapper/yfs path rewrite")
	}

	// 第二步：在所有节点上检查多路径设备映射
	if needMultipath && !skipPathRewrite {
		ctx.Logger.Info("Checking multipath device mappings on %d host(s)...", len(hosts))

		for _, th := range hosts {
			hctx := ctx.ForHost(th)
			nodeMappings[th.Host] = make(map[string]DiskMapping)

			hctx.Logger.Info("Collecting multipath mappings on %s...", th.Host)

			for _, disk := range allDisks {
				// 如果已经是多路径设备，直接记录
				if commonos.IsMultipathDisk(disk) {
					nodeMappings[th.Host][disk] = DiskMapping{
						OriginalDisk:  disk,
						MultipathDisk: disk,
						WWID:          "",
					}
					hctx.Logger.Info("  %s: already multipath device", disk)
					continue
				}

				// 获取原始磁盘的 WWID
				wwid, err := commonos.GetDiskWWID(hctx, disk)
				if err != nil {
					return fmt.Errorf("failed to get WWID for %s on %s: %w", disk, th.Host, err)
				}

				// 通过 WWID 查找对应的多路径设备别名
				cmd := fmt.Sprintf("multipath -ll 2>/dev/null | grep '%s' | head -1 | awk '{print $1}'", wwid)
				result, _ := hctx.Execute(cmd, false)

				var multipathDisk string
				if result != nil && result.GetStdout() != "" {
					alias := strings.TrimSpace(result.GetStdout())
					if alias != "" {
						multipathDisk = fmt.Sprintf("/dev/mapper/%s", alias)
						// 验证多路径设备是否存在
						checkResult, _ := hctx.Execute(fmt.Sprintf("test -b %s || test -e %s", multipathDisk, multipathDisk), false)
						if checkResult == nil || checkResult.GetExitCode() != 0 {
							return fmt.Errorf("multipath device %s not found on %s (WWID: %s)", multipathDisk, th.Host, wwid)
						}
					}
				}

				if multipathDisk == "" {
					return fmt.Errorf("failed to find multipath device for %s (WWID: %s) on %s", disk, wwid, th.Host)
				}

				nodeMappings[th.Host][disk] = DiskMapping{
					OriginalDisk:  disk,
					MultipathDisk: multipathDisk,
					WWID:          wwid,
				}
				hctx.Logger.Info("  %s -> %s (WWID: %s)", disk, multipathDisk, wwid)
			}
		}

		// 第三步：验证所有节点的映射一致性（参照=作用域内首节点）
		ctx.Logger.Info("Validating multipath mapping consistency across hosts...")

		referenceHost := hosts[0].Host
		referenceMappings := nodeMappings[referenceHost]

		for host, mappings := range nodeMappings {
			if host == referenceHost {
				continue
			}

			for disk, refMapping := range referenceMappings {
				nodeMapping, exists := mappings[disk]
				if !exists {
					return fmt.Errorf("disk %s mapping not found on %s", disk, host)
				}

				if nodeMapping.MultipathDisk != refMapping.MultipathDisk {
					return fmt.Errorf("multipath device mismatch for %s: %s on %s vs %s on %s",
						disk, nodeMapping.MultipathDisk, host, refMapping.MultipathDisk, referenceHost)
				}

				if nodeMapping.WWID != "" && refMapping.WWID != "" && nodeMapping.WWID != refMapping.WWID {
					return fmt.Errorf("WWID mismatch for %s: %s on %s vs %s on %s",
						disk, nodeMapping.WWID, host, refMapping.WWID, referenceHost)
				}
			}
		}

		ctx.Logger.Info("OK: Multipath mapping consistency validated across %d host(s) (reference: %s)", len(hosts), referenceHost)

		// 第四步：更新磁盘组参数（raw → /dev/mapper/；按套双写）
		ctx.Logger.Info("Updating diskgroup parameters with multipath devices...")

		updateDiskGroupParam := func(dgStr string) string {
			return MapYACDiskGroupParam(dgStr, func(disk string, _ int) string {
				if mapping, exists := referenceMappings[disk]; exists {
					return mapping.MultipathDisk
				}
				return disk
			})
		}

		updatedSystemdg := updateDiskGroupParam(systemdgStr)
		updatedDatadg := updateDiskGroupParam(datadgStr)
		updatedArchdg := updateDiskGroupParam(archdgStr)

		if updatedSystemdg != systemdgStr {
			ctx.Logger.Info("Updated yac_systemdg: %s -> %s", systemdgStr, updatedSystemdg)
			systemdgStr = updatedSystemdg
		}

		if updatedDatadg != datadgStr {
			ctx.Logger.Info("Updated yac_datadg: %s -> %s", datadgStr, updatedDatadg)
			datadgStr = updatedDatadg
		}

		if updatedArchdg != archdgStr {
			ctx.Logger.Info("Updated yac_archdg: %s -> %s", archdgStr, updatedArchdg)
			archdgStr = updatedArchdg
		}
		ossteps.UpdateSuiteDGParams(ctx.Params, suiteIdx, updatedSystemdg, updatedDatadg, updatedArchdg)

		// 重新收集更新后的磁盘列表
		allDisks = []string{}
		for _, dgStr := range []string{systemdgStr, datadgStr, archdgStr} {
			allDisks = append(allDisks, DiskPathListFromYACDG(dgStr)...)
		}
	}

	// 第五步：/dev/mapper/ → /dev/yfs/ 路径替换
	// B-029 已根据 diskgroup 创建 /dev/yfs/sys{i}, data{i}, arch{i} 符号链接
	if !skipPathRewrite {
		ctx.Logger.Info("Checking /dev/yfs/ symlinks...")

		hctx := ctx.ForHost(hosts[0])

		updatedSystemdgYfs := NormalizeDiskGroupToYfs(systemdgStr, "sys", hctx.Executor, hctx.Logger)
		updatedDatadgYfs := NormalizeDiskGroupToYfs(datadgStr, "data", hctx.Executor, hctx.Logger)
		updatedArchdgYfs := NormalizeDiskGroupToYfs(archdgStr, "arch", hctx.Executor, hctx.Logger)

		if updatedSystemdgYfs != systemdgStr {
			ctx.Logger.Info("Updated yac_systemdg: %s -> %s", systemdgStr, updatedSystemdgYfs)
			systemdgStr = updatedSystemdgYfs
		}
		if updatedDatadgYfs != datadgStr {
			ctx.Logger.Info("Updated yac_datadg: %s -> %s", datadgStr, updatedDatadgYfs)
			datadgStr = updatedDatadgYfs
		}
		if updatedArchdgYfs != archdgStr {
			ctx.Logger.Info("Updated yac_archdg: %s -> %s", archdgStr, updatedArchdgYfs)
			archdgStr = updatedArchdgYfs
		}
		ossteps.UpdateSuiteDGParams(ctx.Params, suiteIdx, updatedSystemdgYfs, updatedDatadgYfs, updatedArchdgYfs)
	}

	allDisks = []string{}
	for _, dgStr := range []string{systemdgStr, datadgStr, archdgStr} {
		allDisks = append(allDisks, DiskPathListFromYACDG(dgStr)...)
	}

	// 第六步：验证磁盘的可见性、属主和权限
	for _, th := range hosts {
		hctx := ctx.ForHost(th)
		hctx.Logger.Info("Validating shared disk visibility, ownership and permissions on %s...", th.Host)
		for _, disk := range allDisks {
			hctx.Logger.Info("Checking disk: %s", disk)
			// 1. 检查磁盘是否存在
			result, _ := hctx.Execute(fmt.Sprintf("test -b %s || test -e %s", disk, disk), false)
			if result == nil || result.GetExitCode() != 0 {
				return fmt.Errorf("disk %s not found on %s", disk, th.Host)
			}

			// 2. 获取磁盘的详细信息
			result, _ = hctx.Execute(fmt.Sprintf("ls -l %s", disk), false)
			if result != nil {
				hctx.Logger.Info("  %s", strings.TrimSpace(result.GetStdout()))
			}

			// 3. 解析符号链接或多路径设备到真实块设备
			var realDevice string
			if commonos.IsMultipathDisk(disk) || strings.HasPrefix(disk, "/dev/yfs/") {
				cmd := fmt.Sprintf("readlink -f %s 2>/dev/null", disk)
				result, _ := hctx.Execute(cmd, false)
				if result != nil && result.GetStdout() != "" {
					realDevice = strings.TrimSpace(result.GetStdout())
					hctx.Logger.Info("  %s -> real device: %s", disk, realDevice)
				}

				if realDevice == "" {
					return fmt.Errorf("failed to resolve real device for %s on %s", disk, th.Host)
				}
			} else {
				realDevice = disk
			}

			// 4. 验证真实设备的属主和权限
			result, _ = hctx.Execute(fmt.Sprintf("stat -c '%%U:%%G %%a' %s", realDevice), false)
			if result == nil || result.GetStdout() == "" {
				return fmt.Errorf("failed to get ownership and permissions for device %s (from %s) on %s", realDevice, disk, th.Host)
			}

			ownerInfo := strings.TrimSpace(result.GetStdout())
			parts := strings.Fields(ownerInfo)
			if len(parts) < 2 {
				return fmt.Errorf("invalid ownership info for device %s (from %s) on %s: %s", realDevice, disk, th.Host, ownerInfo)
			}

			ownerGroup := parts[0] // 格式: user:group
			perm := parts[1]       // 权限

			ownerParts := strings.Split(ownerGroup, ":")
			if len(ownerParts) < 2 {
				return fmt.Errorf("invalid owner format for device %s (from %s) on %s: %s", realDevice, disk, th.Host, ownerGroup)
			}

			actualUser := ownerParts[0]
			actualGroup := ownerParts[1]

			// 5. 验证属主
			if actualUser != user || actualGroup != group {
				return fmt.Errorf("disk %s (real device: %s) on %s has incorrect ownership: %s:%s, expected %s:%s",
					disk, realDevice, th.Host, actualUser, actualGroup, user, group)
			}

			// 6. 验证权限（检查权限是否 >= 666，即至少 rw-rw-rw-）
			permInt, err := strconv.Atoi(perm)
			if err != nil {
				return fmt.Errorf("invalid permission format for device %s (from %s) on %s: %s", realDevice, disk, th.Host, perm)
			}

			expectedPermInt, _ := strconv.Atoi(expectedPerm)
			if permInt < expectedPermInt {
				return fmt.Errorf("disk %s (real device: %s) on %s has insufficient permissions: %s, expected at least %s",
					disk, realDevice, th.Host, perm, expectedPerm)
			}

			if disk != realDevice {
				hctx.Logger.Info("  OK: %s (real: %s): %s:%s, perm %s", disk, realDevice, actualUser, actualGroup, perm)
			} else {
				hctx.Logger.Info("  OK: %s: %s:%s, perm %s", disk, actualUser, actualGroup, perm)
			}
		}
		hctx.Logger.Info("Expected ownership: %s:%s, permissions: %s", user, group, expectedPerm)
		hctx.Logger.Info("Shared disk validation completed on %s", th.Host)
	}
	return nil
}

// targetHostNames 提取 TargetHost 的 host 名列表。
func targetHostNames(hosts []runner.TargetHost) []string {
	out := make([]string, 0, len(hosts))
	for _, th := range hosts {
		out = append(out, th.Host)
	}
	return out
}

// targetHostsInSet 过滤属于集合 set 的 TargetHost 子集（保序）。
func targetHostsInSet(hosts []runner.TargetHost, set []string) []runner.TargetHost {
	want := make(map[string]bool, len(set))
	for _, h := range set {
		want[h] = true
	}
	out := make([]runner.TargetHost, 0, len(set))
	for _, th := range hosts {
		if want[th.Host] {
			out = append(out, th)
		}
	}
	return out
}
