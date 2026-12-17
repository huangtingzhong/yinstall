package cli

import (
	"fmt"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"
	commonos "github.com/yinstall/internal/common/os"
	"github.com/yinstall/internal/logging"
	"github.com/yinstall/internal/runner"
	"github.com/yinstall/internal/ssh"
	ossteps "github.com/yinstall/internal/steps/os"
)

var (
	// OS 子命令参数
	osUser          string
	osUserUID       int
	osGroup         string
	osGroupGID      int
	osDBAGroup      string
	osDBAGroupGID   int
	osUserShell     string
	osUserPassword  string
	osSudoersEnable bool

	osTimezone  string
	osNTPServer string
	osHostname  string

	osSysctlFile       string
	osLimitsFile       string
	osKernelArgsEnable bool
	osKernelArgs       string

	// Hugepages 参数
	osHugepagesEnable bool

	// 单机 OS 下：若设置则让 sysctl 的 shmmax/shmall 与 DB memory percent 对齐；-1 表示不写（按 90% 内存估算）
	osDbMemoryPercent int

	osYumMode             string
	osISODevice           string
	osISOMountpoint       string
	osYumRepoFile         string
	osDepsPkgs            string
	osToolsPkgs           string
	osIgnoreInstallErrors bool
	osZstdSourceTarball   string

	osFirewallMode  string
	osFirewallPorts string
	osSELinuxMode   string

	yacMultipathEnable   bool
	yacMultipathPkgs     string
	yacMultipathConf     string
	yacMultipathAutoWWID bool
	yacUdevRulesFile     string
	yacUdevOwner         string
	yacUdevGroup         string
	yacUdevMode          string

	// 本地磁盘参数
	osLocalDisks []string
	osLocalVG    string
	osLocalLV    string
	osLocalMount string

	// YAC 盘参数：推荐纯路径 /dev/a,/dev/b；兼容旧 role:/dev/...（非 YFS 组名）
	yacSystemDG     string
	yacDataDG       string
	yacArchDG       string // 可选，默认跟随 datadg
	yacArchDGEnable bool   // 是否启用独立 ArchDG 创建

	// YAC SCAN 参数
	yacScanIPs string // local SCAN 模式下逗号分隔的 SCAN IP

	// YAC 自动发现磁盘参数
	yacDiskPattern     string // 过滤磁盘路径的模式（例如 "/dev/sd[c-z]"）
	yacExcludeDisks    string // 排除磁盘列表，逗号分隔（默认 "/dev/sda,/dev/sdb"）
	yacSystemdgSizeMax string // systemdg 分类的最大容量阈值（默认 "10G"）
	yacAutoConfirm     bool   // 自动发现磁盘后跳过人工确认

	// YAC 模式开关（targets>=2 时也会自动启用）
	yacMode bool // --yac：手动启用 YAC（targets>=2 时亦自动启用）
)

var osCmd = &cobra.Command{
	Use:   "os",
	Short: "Execute OS baseline preparation",
	Long: `Execute OS baseline preparation steps including:
  - Check host connectivity
  - Create product user and groups
  - Configure timezone and NTP
  - Set kernel parameters (sysctl)
  - Configure resource limits
  - Install dependencies
  - Configure firewall
  - (Optional) Configure multipath and udev for YAC`,
	RunE:         runOS,
	SilenceUsage: true, // 报错时不显示帮助信息
}

func init() {
	registerAllOSFlags(osCmd, registerOSFlagsConfig{forDB: false})
}

// HostInfo 保存主机信息。
type HostInfo struct {
	Host           string
	Executor       ssh.Executor
	OSInfo         *runner.OSInfo
	TargetPlatform string
	// 多套 HA 时本机所属套下标（host_groups 推导；单套为 -1）
	SuiteIndex int
	// 连通性步骤（B-001/S-01/R-001）PreCheck 写入 Results 的快照，供后续归档步骤使用。
	Hostname    string
	CPUCores    string
	MemoryTotal string
}

// inferTargetPlatformFromFlags guesses target platform when M-001 has not run.
func inferTargetPlatformFromFlags(flags GlobalFlags) string {
	if flags.Local {
		switch runtime.GOOS {
		case "darwin":
			return "darwin"
		case "windows":
			return "windows"
		default:
			return "linux"
		}
	}
	if strings.EqualFold(flags.SSHUser, "Administrator") {
		return "windows"
	}
	return ""
}

func runOS(cmd *cobra.Command, args []string) error {
	applyInstallArchiveDefault(cmd)
	flags := GetGlobalFlags()
	if flags.ListSteps {
		PrintOSStepCatalog()
		return nil
	}

	// 未指定 --targets 时，默认本地执行。
	if len(flags.Targets) == 0 {
		flags.Local = true
		flags.Targets = []string{"localhost"}
	} else {
		flags.Local = false
	}

	// 解析 -t 多套（冒号=套间分隔；重复 flag 按出现顺序拼接）；os 与 db 同按主组分流拓扑。
	targetGroups, err := ParseColonGroups(flags.Targets)
	if err != nil {
		return fmt.Errorf("invalid --targets: %w", err)
	}
	wantHATopology := len(targetGroups) >= 2
	if len(targetGroups) > 0 {
		flags.Targets = FlattenGroups(targetGroups)
	}
	if wantHATopology {
		if _, _, err := ValidateHATargetGroups(targetGroups); err != nil {
			return err
		}
	}

	ResolveOSUserPassword(cmd, flags, osUser, &osUserPassword)

	rid := flags.RunID
	if rid == "" {
		rid = fmt.Sprintf("os-%s", time.Now().Format("20060102-150405"))
	}

	logger, err := newSessionLogger(rid, flags.LogDir)
	if err != nil {
		return fmt.Errorf("failed to initialize logger: %w", err)
	}
	defer logger.Close()

	logger.Info("Starting OS preparation (RunID: %s)", rid)
	logger.Info("Targets: %v", flags.Targets)

	// 判定 YAC 模式：无 ':' 时现网不变（targets>=2 自动 YAC）；有 ':'（HA）按主组节点数分流 SE HA / YAC HA。
	isYACMode := yacMode
	if wantHATopology {
		isYACMode = len(targetGroups[0]) >= 2 || yacMode
	} else {
		isYACMode = yacMode || len(flags.Targets) >= 2
	}
	if wantHATopology {
		logger.Info("HA topology: %d suite(s), %d host(s) total (primary suite: %v)", len(targetGroups), len(flags.Targets), targetGroups[0])
		if isYACMode {
			suiteCount := len(targetGroups)
			// 盘三参：纯路径 + legacy role 拒绝（ParseDiskPathSuites）
			for _, f := range []struct{ raw, name string }{
				{yacSystemDG, "yac-systemdg"}, {yacDataDG, "yac-datadg"}, {yacArchDG, "yac-archdg"},
			} {
				if strings.Contains(f.raw, ":") {
					if _, err := ParseDiskPathSuites(f.raw, f.name, suiteCount); err != nil {
						return err
					}
				}
			}
			// scan-ips 为网段/IP 类，须 ParseAlignedSuites（与 db.go / writeHASuiteParams 一致；勿走盘解析器）
			if _, err := ParseAlignedSuites(yacScanIPs, "yac-scan-ips", suiteCount); err != nil {
				return err
			}
		} else if strings.TrimSpace(yacSystemDG) != "" || strings.TrimSpace(yacDataDG) != "" ||
			strings.TrimSpace(yacArchDG) != "" || strings.TrimSpace(yacScanIPs) != "" {
			// SE HA 禁 --yac-* 盘/SCAN 参数（CE 备组须 --yac；与 db 校验一致）。
			return fmt.Errorf("--yac-systemdg/--yac-datadg/--yac-archdg/--yac-scan-ips are not supported for SE HA (--targets ':' suites without --yac)")
		}
	}
	if isYACMode {
		logger.Info("YAC mode: enabled (%d hosts)", len(flags.Targets))
	} else if wantHATopology {
		logger.Info("SE HA mode: %d host(s) across %d suite(s)", len(flags.Targets), len(targetGroups))
	} else {
		logger.Info("Standalone mode: single host")
	}

	params := buildOSParams(isYACMode, len(flags.Targets))
	if wantHATopology {
		if err := writeHASuiteParams(params, targetGroups, logger); err != nil {
			return err
		}
	}
	params["sudo"] = flags.UseSudo
	params["ssh_port"] = flags.SSHPort
	params["yasboot_ssh_port"] = flags.YasbootSSHPort

	if cmd.Flags().Changed("db-memory-percent") {
		if err := validateMemoryPercent("--db-memory-percent", osDbMemoryPercent); err != nil {
			return err
		}
		params["os_sysctl_shm_use_max_ram_only"] = false
		params["db_memory_percent"] = osDbMemoryPercent
	} else {
		params["os_sysctl_shm_use_max_ram_only"] = true
		params["db_memory_percent"] = 90
	}

	allSteps := ossteps.GetAllSteps()
	steps := filterSteps(allSteps, flags)

	if len(steps) == 0 {
		logger.Info("No steps to execute after filtering")
		return nil
	}

	logger.Info("Steps to execute: %d", len(steps))
	for _, s := range steps {
		logger.Info("  [%s] %s", s.ID, s.Name)
	}

	// 连通步始终从完整 registry 取 B-001（保证 OSInfo 探测），即使 -s 未包含 B-001。
	var connectivityStep *runner.Step
	for _, step := range allSteps {
		if step.ID == ossteps.FirstStepID() {
			connectivityStep = step
			break
		}
	}
	var otherSteps []*runner.Step
	for _, step := range steps {
		if step.ID != "B-001" {
			otherSteps = append(otherSteps, step)
		}
	}
	plannedProgress := len(steps) // BUG-09：分母=最终列表全长（冻结）
	if flags.ArchiveOnSuccess && !flags.DryRun && !flags.Precheck {
		plannedProgress += CountArchiveCollectSteps("os", isYACMode, flags)
	}
	progress := runner.NewStepProgress(plannedProgress)
	totalSteps := progress.Total()

	// Phase 1：连通性检查
	connResult, err := RunConnectivityPhase(connectivityStep, flags.Targets, flags, params, logger, 0, totalSteps, progress)
	if err != nil {
		return err
	}
	hostInfos := connResult.HostInfos

	defer func() {
		for _, info := range hostInfos {
			info.Executor.Close()
		}
	}()

	// Phase 2：Global + 逐主机步骤
	phaseResult := RunPerHostStepsEx(otherSteps, hostInfos, params, flags, logger, 0, totalSteps, nil, nil, progress)

	if phaseResult.LastError != nil {
		logger.Error("OS preparation completed with errors")
		logger.Info("Check debug logs at: %s", logger.DebugLogPath())
		return phaseResult.LastError
	}
	if flags.Precheck && (connResult.PrecheckFailed || phaseResult.PrecheckFailed) {
		return fmt.Errorf("precheck failed")
	}

	installSnap := buildInstallParamsSnapshot("os", rid, params, collectStepIDs(steps))
	runInstallArchiveCollect("os", isYACMode, progress, hostInfos, installSnap, nil, flags, logger)

	logger.Info("OS preparation completed successfully")
	return nil
}

// buildOSYumISOParams 返回 YUM/ISO 相关 ctx.Params 条目（os / db / stressos 共用）。
// os_yum_mode 保留原始串（IP/URL），由 commonos.ParseYumMode / GetYumMode 解析。
func buildOSYumISOParams() map[string]interface{} {
	return map[string]interface{}{
		"os_yum_mode":       strings.TrimSpace(osYumMode),
		"os_iso_device":     osISODevice,
		"os_iso_mountpoint": osISOMountpoint,
		"os_yum_repo_file":  osYumRepoFile,
	}
}

func buildOSParams(isYACMode bool, targetCount int) map[string]interface{} {
	fwMode, err := commonos.NormalizeFirewallMode(osFirewallMode)
	if err != nil {
		fwMode = strings.TrimSpace(osFirewallMode)
	}
	params := map[string]interface{}{
		"os_user":                    osUser,
		"os_user_uid":                osUserUID,
		"os_group":                   osGroup,
		"os_group_gid":               osGroupGID,
		"os_dba_group":               osDBAGroup,
		"os_dba_group_gid":           osDBAGroupGID,
		"os_user_shell":              osUserShell,
		"os_user_password":           osUserPassword,
		"os_sudoers_enable":          osSudoersEnable,
		"os_timezone":                commonos.ResolveOSTimezone(osTimezone),
		"os_ntp_server":              osNTPServer,
		"os_hostname":                osHostname,
		"os_hostname_default_prefix": "yashandb",
		"os_sysctl_file":             osSysctlFile,
		"os_limits_file":             osLimitsFile,
		"os_kernel_args_enable":      osKernelArgsEnable,
		"os_kernel_args":             osKernelArgs,
		"os_hugepages_enable":        osHugepagesEnable,
		"os_deps_db_packages":        osDepsPkgs,
		"os_deps_tools_packages":     osToolsPkgs,
		"os_ignore_install_errors":   osIgnoreInstallErrors,
		"os_zstd_source_tarball":     osZstdSourceTarball,
		"os_firewall_mode":           fwMode,
		"os_firewall_ports":          osFirewallPorts,
		"os_selinux_mode":            osSELinuxMode,
		"yac_mode":                   isYACMode,
		"yac_target_count":           targetCount,
		"yac_multipath_enable":       yacMultipathEnable,
		"yac_multipath_packages":     yacMultipathPkgs,
		"yac_multipath_conf":         yacMultipathConf,
		"yac_multipath_auto_wwid":    yacMultipathAutoWWID,
		"yac_udev_rules_file":        yacUdevRulesFile,
		"yac_udev_owner":             yacUdevOwner,
		"yac_udev_group":             yacUdevGroup,
		"yac_udev_mode":              yacUdevMode,
		"os_local_disks":             osLocalDisks,
		"os_local_vg":                osLocalVG,
		"os_local_lv":                osLocalLV,
		"os_local_mount":             osLocalMount,
		"yac_systemdg":               yacSystemDG,
		"yac_datadg":                 yacDataDG,
		"yac_archdg":                 yacArchDG,
		"yac_archdg_enable":          yacArchDGEnable,
		"yac_scan_ips":               yacScanIPs,
		"yac_disk_pattern":           yacDiskPattern,
		"yac_exclude_disks":          yacExcludeDisks,
		"yac_systemdg_size_max":      yacSystemdgSizeMax,
		"yac_auto_confirm":           yacAutoConfirm,
	}
	for k, v := range buildOSYumISOParams() {
		params[k] = v
	}
	return params
}

const (
	sshConnectMaxRetries = 3
	sshConnectRetryDelay = 5 * time.Second
)

func createExecutor(target string, flags GlobalFlags, logger *logging.Logger, stepID string) (ssh.Executor, error) {
	return createExecutorWithTargetOS(target, flags, logger, stepID, "")
}

func createExecutorWithTargetOS(target string, flags GlobalFlags, logger *logging.Logger, stepID string, targetOS string) (ssh.Executor, error) {
	if flags.Local {
		cfg := ssh.Config{
			Host:       target,
			AuthMethod: "local",
			Logger:     logger,
			StepID:     stepID,
			TargetOS:   targetOS,
		}
		return ssh.NewExecutor(cfg)
	}
	if targetOS == ssh.TargetOSWindows || strings.EqualFold(flags.SSHUser, "Administrator") {
		return createWindowsExecutor(target, flags, logger, stepID)
	}
	cfg := ssh.Config{
		Host:       target,
		Port:       flags.SSHPort,
		User:       flags.SSHUser,
		AuthMethod: flags.SSHAuth,
		Password:   flags.SSHPassword,
		KeyPath:    flags.SSHKeyPath,
		Logger:     logger,
		StepID:     stepID,
		TargetOS:   targetOS,
	}
	return connectSSHWithRetry(cfg, flags.SSHPassword != "", logger)
}

// connectSSHWithRetry 建立 SSH/本地 Executor；未显式提供密码时走 key→默认密码 fallback。
func connectSSHWithRetry(cfg ssh.Config, passwordProvided bool, logger *logging.Logger) (ssh.Executor, error) {
	if cfg.AuthMethod == "local" {
		return ssh.NewExecutor(cfg)
	}

	target := cfg.Host
	stepID := cfg.StepID
	defaultPassword := defaultSSHPassword()
	connectInfo := ssh.BuildConnectAttemptInfo(cfg, passwordProvided, defaultPassword)
	var (
		executor ssh.Executor
		lastErr  error
	)
	for attempt := 1; attempt <= sshConnectMaxRetries; attempt++ {
		ssh.LogConnectStart(logger, connectInfo, stepID, attempt, sshConnectMaxRetries)
		connStart := time.Now()
		if !passwordProvided {
			executor, lastErr = ssh.NewExecutorWithFallback(cfg, defaultPassword)
		} else {
			executor, lastErr = ssh.NewExecutor(cfg)
		}
		if lastErr == nil {
			ssh.LogConnectResult(logger, connectInfo, stepID, true, "", time.Since(connStart))
			return executor, nil
		}
		ssh.LogConnectResult(logger, connectInfo, stepID, false, lastErr.Error(), time.Since(connStart))
		if attempt < sshConnectMaxRetries {
			if logger != nil {
				logger.Warn("SSH connection attempt %d/%d failed for %s:\n%s  Error: %v\nretrying in %v...",
					attempt, sshConnectMaxRetries, target, connectInfo.FormatBlock(), lastErr, sshConnectRetryDelay)
			}
			time.Sleep(sshConnectRetryDelay)
		}
	}
	return nil, ssh.WrapConnectErrorAfterRetries(connectInfo, sshConnectMaxRetries, lastErr)
}

// defaultSSHPassword 返回默认SSH密码
func defaultSSHPassword() string {
	// 可以从环境变量或配置文件读取默认密码
	// 这里暂时返回空字符串，表示不使用默认密码
	return ""
}

// runnerExecAdapter 将 ssh.Executor 适配为 runner.Executor，供 StepContext 使用（runner 仅依赖接口，实现来自 ssh/executor.go）
type runnerExecAdapter struct {
	e ssh.Executor
}

func (a *runnerExecAdapter) Execute(cmd string, sudo bool) (runner.ExecResult, error) {
	return a.e.Execute(cmd, sudo)
}

func (a *runnerExecAdapter) Host() string {
	return a.e.Host()
}

func (a *runnerExecAdapter) Close() error {
	return a.e.Close()
}

func (a *runnerExecAdapter) Upload(localPath, remotePath string, uploadCtx *ssh.UploadContext) error {
	return a.e.Upload(localPath, remotePath, uploadCtx)
}

func (a *runnerExecAdapter) SetExecuteTimeout(d time.Duration) {
	if s, ok := a.e.(interface{ SetExecuteTimeout(time.Duration) }); ok {
		s.SetExecuteTimeout(d)
	}
}

// SSHExecutor exposes the underlying transport for type assertions when needed.
func (a *runnerExecAdapter) SSHExecutor() ssh.Executor {
	if a == nil {
		return nil
	}
	return a.e
}
