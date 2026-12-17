// clean_db_release_vip.go - BUG-05：clean 释放 YAC VIP（内核态 secondary 地址，进程清理不触及）
// FixedID CLEAN-DB-VIP 不占用/挪动既有 CLEAN-DB-00x 顺序编号。

package clean

import (
	"fmt"
	"path"
	"regexp"
	"strings"

	commonos "github.com/yinstall/internal/common/os"
	"github.com/yinstall/internal/runner"
)

// clusterTOMLVipRe 匹配集群 toml 节点 vip 行：vip = "10.10.10.184/24,10.10.10.185/24"。
var clusterTOMLVipRe = regexp.MustCompile(`(?m)^\s*vip\s*=\s*"([^"]+)"`)

// ExtractClusterTOMLVIPs 从集群 toml 文本提取全部 VIP（形如 ip/prefix，去重保序；纯函数供单测）。
func ExtractClusterTOMLVIPs(content string) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range clusterTOMLVipRe.FindAllStringSubmatch(content, -1) {
		for _, v := range strings.Split(m[1], ",") {
			if v = strings.TrimSpace(v); v != "" && !seen[v] {
				seen[v] = true
				out = append(out, v)
			}
		}
	}
	return out
}

// vipAddrDelCmd 构造按 IP 匹配并删除本机网卡 secondary 地址的命令（从 ip 输出取实际 ip/prefix 串）。
// awk 用默认 FS（连续空白折叠；ip -o 的网卡名与 inet 间是多空格，固定 [ /] 分隔会产生空字段致匹配恒失败），
// split($4,a,"/") 按 / 拆 "ip/prefix" 取 IP 精确比较。
func vipAddrDelCmd(vipIP string) string {
	return fmt.Sprintf(`ip -o -4 addr show | awk -v v=%s '{n=split($4,a,"/"); if (n>=2 && a[1]==v) print $2, $4}' | while read dev addr; do [ -n "$dev" ] && ip addr del "$addr" dev "$dev" && echo "released $addr from $dev" || echo "failed $addr on $dev"; done`,
		commonos.ShellSingleQuote(vipIP))
}

// vipIPOnly 取 VIP 串的 IP 部分（"10.10.10.184/24" → "10.10.10.184"；无斜杠原样返回）。
func vipIPOnly(vip string) string {
	if i := strings.Index(vip, "/"); i > 0 {
		return vip[:i]
	}
	return vip
}

// StepCleanReleaseYACVIPs 释放各目标机网卡上属于本集群的 VIP（YAC 专属；BUG-05）。
// 读 stage 集群 toml 的 vip 列表 → 逐台匹配删除；toml 缺失/无 vip → Info 跳过；任何失败仅 Warn 不阻断 clean。
func StepCleanReleaseYACVIPs() *runner.Step {
	return &runner.Step{
		Name:        "Release YAC VIPs",
		Description: "Release cluster VIPs (secondary NIC addresses) left after process cleanup",
		Tags:        []string{"clean", "db", "yac", "vip"},
		Optional:    true,
		Global:      true, // Action 内部自遍历全部目标主机，全局只跑一次

		PreCheck: func(ctx *runner.StepContext) error {
			if !ctx.GetParamBool("yac_mode", false) {
				return fmt.Errorf("not in YAC mode, skipping VIP release")
			}
			return nil
		},

		Action: func(ctx *runner.StepContext) error {
			stageDir := ctx.GetParamString("db_stage_dir", "/home/yashan/install")
			clusterName := ctx.GetParamString("db_cluster_name", "yashandb")
			tomlPath := path.Join(stageDir, clusterName+".toml")

			hosts := ctx.HostsToRun()
			if len(hosts) == 0 {
				return nil
			}
			first := ctx.ForHost(hosts[0])
			res, _ := first.Execute(fmt.Sprintf("cat %s 2>/dev/null", commonos.ShellSingleQuote(tomlPath)), false)
			if res == nil || res.GetExitCode() != 0 || strings.TrimSpace(res.GetStdout()) == "" {
				ctx.Logger.Info("Cluster toml %s not readable; skip VIP release (VIPs, if any, must be removed manually)", tomlPath)
				return nil
			}
			vips := ExtractClusterTOMLVIPs(res.GetStdout())
			if len(vips) == 0 {
				ctx.Logger.Info("No vip entries in %s (single-node SE?); skip VIP release", tomlPath)
				return nil
			}
			ctx.Logger.Info("Releasing %d VIP(s) from %s on %d host(s): %v", len(vips), tomlPath, len(hosts), vips)

			released := 0
			for _, th := range hosts {
				hctx := ctx.ForHost(th)
				for _, vip := range vips {
					r, _ := hctx.Execute(vipAddrDelCmd(vipIPOnly(vip)), true)
					if r == nil || r.GetExitCode() != 0 {
						// 本机未持有该 VIP 属正常（VIP 只挂一台）；命令失败才 Warn
						if r != nil {
							hctx.Logger.Warn("VIP release command failed on %s for %s (exit %d)", th.Host, vip, r.GetExitCode())
						}
						continue
					}
					for _, line := range strings.Split(strings.TrimSpace(r.GetStdout()), "\n") {
						line = strings.TrimSpace(line)
						switch {
						case strings.HasPrefix(line, "released "):
							released++
							hctx.Logger.Info("  %s: %s", th.Host, line)
						case strings.HasPrefix(line, "failed "):
							hctx.Logger.Warn("  %s: %s (remove manually with: ip addr del <vip> dev <dev>)", th.Host, line)
						}
					}
				}
			}
			if released == 0 {
				ctx.Logger.Info("No VIPs were held on targets; nothing to release")
			} else {
				ctx.Logger.Info("Released %d VIP address(es)", released)
			}
			return nil
		},

		PostCheck: func(ctx *runner.StepContext) error {
			return nil
		},
	}
}
