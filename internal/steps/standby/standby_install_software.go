// e012_install_software.go - 安装软件到备库节点
// 本步骤在主库执行 yasboot host add 将软件安装到备库节点
// 执行 yasboot 命令前会先 source 环境变量配置文件

package standby

import (
	"fmt"
	"strings"

	"github.com/yinstall/internal/runner"
	dbsteps "github.com/yinstall/internal/steps/db"
)

// stepInstallSoftware 安装软件到备库节点步骤
func stepInstallSoftware() *runner.Step {
	return &runner.Step{
		Name:        "Install Software on Standby",
		Description: "Install YashanDB software on standby nodes using yasboot host add",
		Tags:        []string{"standby", "install"},

		PreCheck: func(ctx *runner.StepContext) error {
			// 同机扩容已绑定 host-id：跳过 host add（即使 stage 残留 hosts_add.toml）
			if strings.TrimSpace(ctx.GetParamString("standby_host_id", "")) != "" {
				return nil
			}
			stageDir := ctx.GetParamString("db_stage_dir", "/home/yashan/install")
			hostsAddFile := fmt.Sprintf("%s/hosts_add.toml", stageDir)
			result, _ := ctx.Execute(fmt.Sprintf("test -f %s", hostsAddFile), false)
			if result == nil || result.GetExitCode() != 0 {
				return runner.SkipPrecheckDryRunWhenUpstreamArtifactMissing(ctx, fmt.Errorf("hosts_add.toml not found, run E-011 first"))
			}

			return nil
		},

		Action: func(ctx *runner.StepContext) error {
			standbyLogPhase(ctx, "plan", "E-012: Install Software on Standby")
			if hid := strings.TrimSpace(ctx.GetParamString("standby_host_id", "")); hid != "" {
				ctx.Logger.Info("Same-host expansion (host-id=%s): skip yasboot host add (reuse existing host software/agent)", hid)
				// K6/BUG-11：同机路径同样执行兜底（幂等；显式取 params 备机集合，缺失回退 ctx）
				if err := runLibsslFallbackForStandby(ctx, GetPrimaryOSUser(ctx), ctx.GetParamString("db_cluster_name", "yashandb")); err != nil {
					return err
				}
				standbyLogPhase(ctx, "install-done", "skip host add (same-host)")
				return nil
			}
			stageDir := ctx.GetParamString("db_stage_dir", "/home/yashan/install")
			hostsAddFile := fmt.Sprintf("%s/hosts_add.toml", stageDir)
			result, _ := ctx.Execute(fmt.Sprintf("test -f %s", hostsAddFile), false)
			if result == nil || result.GetExitCode() != 0 {
				return fmt.Errorf("hosts_add.toml not found at %s", hostsAddFile)
			}
			standbyLogPhase(ctx, "install-start", "standby software")
			primaryUser := GetPrimaryOSUser(ctx)
			depsPackage := ctx.GetParamString("db_deps_package", "")

			ctx.Logger.Info("Installing software on standby nodes")
			ctx.Logger.Info("  Config file: %s", hostsAddFile)
			ctx.Logger.Info("  Primary user: %s", primaryUser)

			// Get primary environment file path
			envFile, err := GetPrimaryEnvFile(ctx)
			if err != nil {
				return fmt.Errorf("failed to get primary environment file: %w", err)
			}
			ctx.Logger.Info("Using primary environment file: %s", envFile)
			if err := SyncPrimaryClusterNameFromEnvFile(ctx, envFile); err != nil {
				return err
			}
			clusterName := ctx.GetParamString("db_cluster_name", "yashandb")
			ctx.Logger.Info("  Cluster: %s", clusterName)

			// Build yasboot host add command
			// Add --force to skip check for existing cluster config files
			var hostAddCmd string
			if depsPackage != "" {
				ctx.Logger.Info("  Using deps package: %s", depsPackage)
				hostAddCmd = fmt.Sprintf("cd %s && yasboot host add -c %s -t %s --deps %s --force",
					stageDir, clusterName, hostsAddFile, depsPackage)
			} else {
				hostAddCmd = fmt.Sprintf("cd %s && yasboot host add -c %s -t %s --force",
					stageDir, clusterName, hostsAddFile)
			}

			// 与 E-011 相同：用 runYasbootOnPrimaryWithEnvFile，避免 ExecuteAsUserWithEnv* 破坏 -p 引号且忽略退出码导致误报成功
			ctx.Logger.Info("Running: yasboot host add ...")
			result, err = runYasbootOnPrimaryWithEnvFile(ctx, primaryUser, envFile, hostAddCmd)
			if err != nil {
				var combined string
				if result != nil {
					combined = YasbootCombinedOutput(result.GetStdout(), result.GetStderr())
				}
				hint := ExplainYasbootHostAddFailure(combined)
				ctx.Logger.Error("E-012 yasboot host add failed: %s", hint)
				if combined != "" {
					ctx.Logger.Error("--- full yasboot host add output ---\n%s", combined)
				}
				return fmt.Errorf("failed to install software on standby: %w\n%s", err, hint)
			}

			if result != nil && result.GetStdout() != "" {
				ctx.Logger.Info("Command output:")
				for _, line := range strings.Split(result.GetStdout(), "\n") {
					if line != "" {
						ctx.Logger.Info("  %s", line)
					}
				}
			}

			// K6/BUG-11：软件落盘后对备库节点执行兜底并校验（E-013 起实例前；失效当场失败）
			if err := runLibsslFallbackForStandby(ctx, primaryUser, clusterName); err != nil {
				return err
			}

			ctx.Logger.Info("Software installation on standby nodes completed")
			standbyLogPhase(ctx, "install-done", "standby software")
			return nil
		},

		PostCheck: func(ctx *runner.StepContext) error {
			primaryUser := GetPrimaryOSUser(ctx)

			// Get primary environment file path
			envFile, err := GetPrimaryEnvFile(ctx)
			if err != nil {
				ctx.Logger.Warn("Failed to get primary environment file: %v", err)
				return nil // PostCheck 允许失败
			}
			_ = SyncPrimaryClusterNameFromEnvFile(ctx, envFile)
			clusterName := ctx.GetParamString("db_cluster_name", "yashandb")

			// Check yasagent status（不强制成功，避免次要失败阻断）
			result, _ := runYasbootOnPrimaryWithEnvFileNoCheck(ctx, primaryUser, envFile,
				fmt.Sprintf("yasboot process yasagent status -c %s", clusterName))
			if result != nil && result.GetStdout() != "" {
				ctx.Logger.Info("Yasagent status:")
				for _, line := range strings.Split(result.GetStdout(), "\n") {
					if line != "" {
						ctx.Logger.Info("  %s", line)
					}
				}
			}

			return nil
		},
	}
}

// runLibsslFallbackForStandby 对备机集合执行 libssl/libcrypto 兜底并校验（BUG-11）。
// 优先取 cli 注入的 params["standby_target_hosts"]（standby 域 ctx.TargetHosts 恒空，
// 直接用 RunLibsslFallbackAllHosts 会回退打到主库）；校验失败返回 error 使 E-012 当场失败。
func runLibsslFallbackForStandby(ctx *runner.StepContext, user, clusterName string) error {
	if hosts, ok := ctx.Params["standby_target_hosts"].([]runner.TargetHost); ok && len(hosts) > 0 {
		return dbsteps.RunLibsslFallbackOnTargets(ctx, hosts, user, clusterName)
	}
	ctx.Logger.Warn("standby_target_hosts missing in params; libssl fallback falls back to ctx hosts (may only reach OM host)")
	dbsteps.RunLibsslFallbackAllHosts(ctx, user, clusterName)
	return nil
}
