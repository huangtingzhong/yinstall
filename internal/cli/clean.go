package cli

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	commonos "github.com/yinstall/internal/common/os"
	"github.com/yinstall/internal/runner"
	"github.com/yinstall/internal/ssh"
	"github.com/yinstall/internal/steps/clean"
	ycmsteps "github.com/yinstall/internal/steps/ycm"
)

// NewCleanCommand 创建 clean 子命令。
func NewCleanCommand() *cobra.Command {
	var (
		cleanType            string
		yasdbHome            string
		yasdbData            string
		yasdbLog             string
		clusterName          string
		osUser               string
		ycmHome              string
		ycmInstallDir        string
		ympHome              string
		ympUser              string
		cleanYACDisks        string
		cleanEnvFile         string
		dbCleanAdminPassword string
		skipClusterDetach    bool
		forceCleanPrimary    bool
		dbCleanPrimaryIP     string
		dbCleanPort          int
		dbCleanStageDir      string
		ycmCleanPort         int
		ycmCleanServiceName  string
		ympCleanPort         int
	)

	cmd := &cobra.Command{
		Use:   "clean",
		Short: "Clean YashanDB/YCM/YMP installations",
		Long: `Clean YashanDB/YCM/YMP installations by stopping processes and removing directories.

Supported cleanup types:
  - db:  Clean YashanDB installation (default). Paths align with yinstall db: non-default --db-port infers *_<port> dirs when paths not overridden.
        For a standby target, the default flow first runs yasboot node remove --purge (requires --db-admin-password), then local wipe.
        Detach prefers the target host; if local env is missing, falls back to SSH OM (global -M/--om or om_addr) using global -u/-p/--ssh-port.
        If detach cannot run, the step fails (avoids ghost hosts) unless --skip-cluster-detach.
        Use --skip-cluster-detach for local-only wipe; primary targets require --force-clean-primary.
  - ycm: Clean YCM installation. Non-default --ycm-port infers /opt/ycm_<port>/ycm when --ycm-home and --ycm-install-dir not set.
  - ymp: Clean YMP installation. Non-default --ymp-port infers /opt/ymp_<port> when --ymp-home not set.

YAC note: cleanup does NOT auto-enable YAC mode from multiple targets (-t a,b may be several standalone SE
hosts); pass --yac explicitly for shared-disk/VIP cleanup, otherwise shared disks and VIPs are left behind.`,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			// 获取全局参数
			globalFlags := GetGlobalFlags()
			if globalFlags.ListSteps {
				PrintCleanStepCatalog()
				return nil
			}

			// 校验并规范化清理类型
			cleanType = strings.ToLower(cleanType)
			if cleanType != "db" && cleanType != "ycm" && cleanType != "ymp" {
				fmt.Fprintf(os.Stderr, "Error: invalid cleanup type: %s (must be db, ycm, or ymp)\n", cleanType)
				return fmt.Errorf("invalid cleanup type: %s (must be db, ycm, or ymp)", cleanType)
			}

			if len(globalFlags.Targets) == 0 {
				// 未指定 --targets 时，默认本地执行（与 db/os/ycm/ymp 一致）。
				globalFlags.Local = true
				globalFlags.Targets = []string{"localhost"}
			}

			// 解析 targets：冒号多套（第 1 套主、其后备）；清理顺序为备套先、主套后；单套与现网一致。
			targetGroups, perr := ParseColonGroups(globalFlags.Targets)
			if perr != nil {
				fmt.Fprintf(os.Stderr, "Error: %v\n", perr)
				return perr
			}
			var parsedTargets []string
			if len(targetGroups) > 1 {
				for _, g := range targetGroups[1:] {
					parsedTargets = append(parsedTargets, g...)
				}
				parsedTargets = append(parsedTargets, targetGroups[0]...)
			} else if len(targetGroups) == 1 {
				parsedTargets = targetGroups[0]
			}

			if len(parsedTargets) == 0 {
				fmt.Fprintf(os.Stderr, "Error: no valid target IP addresses provided\n")
				return fmt.Errorf("no valid target IP addresses provided")
			}

			// 校验不同类型的参数与端口
			switch cleanType {
			case "db":
				if err := validatePort("--db-port", dbCleanPort); err != nil {
					return err
				}
			case "ycm":
				if err := validatePort("--ycm-port", ycmCleanPort); err != nil {
					return err
				}
			case "ymp":
				if err := validatePort("--ymp-port", ympCleanPort); err != nil {
					return err
				}
			}

			if cleanType == "db" {
				applyCleanDBUserPathDefaults(cmd, osUser, dbCleanPort, &dbCleanStageDir, &yasdbHome, &yasdbData, &yasdbLog, &clusterName)
			} else {
				applyCleanPathInference(cmd, cleanType,
					dbCleanPort, &yasdbHome, &yasdbData, &yasdbLog, &clusterName,
					ycmCleanPort, &ycmHome, &ycmInstallDir,
					ympCleanPort, &ympHome,
				)
			}

			// 初始化 cleanup 日志（建连前，与 db/os 一致以便记录 SSH 重试）
			rid := fmt.Sprintf("clean-%s-%s", cleanType, time.Now().Format("20060102-150405"))
			logger, err := newSessionLogger(rid, GetGlobalFlags().LogDir)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error: failed to initialize logger: %v\n", err)
				return fmt.Errorf("failed to initialize logger: %w", err)
			}
			defer logger.Close()

			// 创建目标主机连接（复用 createExecutor：key fallback + 重试）
			var hostInfos []*HostInfo
			for _, target := range parsedTargets {
				var exec ssh.Executor
				var err error
				exec, err = createExecutor(target, globalFlags, logger, "")
				if err != nil {
					fmt.Fprintf(os.Stderr, "Error: failed to create SSH executor for %s: %v\n", target, err)
					return fmt.Errorf("failed to create SSH executor for %s: %w", target, err)
				}
				hostInfos = append(hostInfos, &HostInfo{
					Host:           target,
					Executor:       exec,
					TargetPlatform: inferCleanTargetPlatform(cleanType, globalFlags),
				})
			}

			// 决定要执行的清理步骤
			var steps []*runner.Step
			switch cleanType {
			case "db":
				steps = clean.GetDBCleanSteps()
			case "ycm":
				steps = []*runner.Step{clean.GetStepByID("CLEAN-YCM")}
			case "ymp":
				steps = []*runner.Step{clean.GetStepByID("CLEAN-YMP")}
			}

			steps = filterSteps(steps, globalFlags)
			if len(steps) == 0 {
				fmt.Fprintf(os.Stderr, "Error: no cleanup steps to run for type %s after step filters (--include-steps / --exclude-steps / tags)\n", cleanType)
				return fmt.Errorf("no cleanup steps to run for type %s after step filters", cleanType)
			}

			// 构造参数 map
			params := make(map[string]interface{})
			params["sudo"] = globalFlags.UseSudo
			params["local_mode"] = globalFlags.Local
			params["yasdb_home"] = yasdbHome
			params["yasdb_data"] = yasdbData
			params["yasdb_log"] = yasdbLog
			params["db_cluster_name"] = clusterName
			params["os_user"] = osUser
			params["ycm_home"] = ycmHome
			if cleanType == "ycm" {
				params["ycm_port"] = ycmCleanPort
				params["ycm_install_dir"] = ycmInstallDir
				params["ycm_service_name"] = ycmCleanServiceName
				params["ycm_home_explicit"] = cmd.Flags().Changed("ycm-home")
				params["ycm_install_dir_explicit"] = cmd.Flags().Changed("ycm-install-dir")
			}
			params["ymp_home"] = ympHome
			params["ymp_user"] = ympUser
			params["clean_yac_disks"] = cleanYACDisks
			if cleanType == "db" {
				if !yacMode && len(parsedTargets) >= 2 {
					logger.Warn("clean: %d targets without --yac; if they belong to one YAC cluster, add --yac or shared disks/VIPs will not be cleaned", len(parsedTargets))
				}
				params["yac_mode"] = yacMode
				params["db_begin_port"] = dbCleanPort
				params["db_stage_dir"] = dbCleanStageDir
				params["db_admin_password"] = dbCleanAdminPassword
				params["skip_cluster_detach"] = skipClusterDetach
				params["force_clean_primary"] = forceCleanPrimary
				params["om_ip"] = strings.TrimSpace(globalFlags.OmIP)
				params["primary_ip"] = strings.TrimSpace(dbCleanPrimaryIP)
				params["ssh_user"] = globalFlags.SSHUser
				params["ssh_password"] = globalFlags.SSHPassword
				params["ssh_port"] = globalFlags.SSHPort
				params["ssh_key_path"] = globalFlags.SSHKeyPath
				params["ssh_auth"] = globalFlags.SSHAuth
				if strings.TrimSpace(cleanEnvFile) != "" {
					params["clean_env_file"] = cleanEnvFile
				}
			}

			defer func() {
				for _, info := range hostInfos {
					info.Executor.Close()
				}
			}()

			progress := runner.NewStepProgress(len(steps)) // BUG-09：分母=最终列表全长（冻结）
			logger.Info("======== %s cleanup on %d target(s) ========", strings.ToUpper(cleanType), len(hostInfos))

			phaseResult := RunPerHostStepsEx(steps, hostInfos, params, globalFlags, logger, 0, progress.Total(), nil, nil, progress)
			if phaseResult.PrecheckFailed {
				return fmt.Errorf("precheck failed during %s cleanup", cleanType)
			}
			if phaseResult.LastError != nil {
				return phaseResult.LastError
			}

			logger.Info("All %s cleanup tasks completed successfully", cleanType)
			return nil
		},
	}

	// 注册 flags
	cmd.Flags().StringVar(&cleanType, "type", "db", "Cleanup type: db, ycm, or ymp (default: db)")

	// DB 专用 flags
	cmd.Flags().StringVar(&yasdbHome, "yasdb-home", "/data/yashan/yasdb_home", "YashanDB installation directory (for DB cleanup)")
	cmd.Flags().StringVar(&yasdbData, "yasdb-data", "/data/yashan/yasdb_data", "YashanDB data directory (for DB cleanup)")
	cmd.Flags().StringVar(&yasdbLog, "yasdb-log", "/data/yashan/log", "YashanDB log directory (for DB cleanup)")
	cmd.Flags().StringVar(&dbCleanStageDir, "db-stage-dir", "/home/yashan/install", "DB package stage directory (for DB cleanup; auto-appends _<port> for non-default ports)")
	cmd.Flags().StringVar(&clusterName, "cluster-name", "yashandb", "YashanDB cluster name (for DB cleanup)")
	cmd.Flags().MarkHidden("cluster-name")
	cmd.Flags().StringVar(&osUser, "os-user", "yashan", "OS user for YashanDB installation (for DB cleanup)")
	cmd.Flags().StringVar(&cleanEnvFile, "env-file", "", "Explicit path to YashanDB env file on remote host (auto-discovered if omitted; sourced before DB commands)")
	cmd.Flags().StringVar(&dbCleanAdminPassword, "db-admin-password", "", "SYS password for yasboot node remove when cleaning a standby (required unless --skip-cluster-detach)")
	cmd.Flags().BoolVar(&skipClusterDetach, "skip-cluster-detach", false, "Skip yasboot node/host remove; only local process/dir wipe (legacy behavior)")
	cmd.Flags().BoolVar(&forceCleanPrimary, "force-clean-primary", false, "Allow cleaning a primary target (skips node remove; local wipe only — dangerous). If yasboot env/OM is missing, detach is skipped and local wipe continues")
	cmd.Flags().StringVar(&dbCleanPrimaryIP, "primary-ip", "", "Optional primary IP hint for detach logs/validation (not required; status auto-detects)")
	cmd.Flags().StringVar(&cleanYACDisks, "clean-yac-disks", "", "Clean YAC shared disks: 'auto' to query via ycsctl, or comma-separated paths like '/dev/mapper/sys1,/dev/mapper/sys2'")
	registerYACModeFlagUsage(cmd, "Enable YAC cluster mode cleanup (shared disks + VIPs); NOT auto-enabled from multiple targets - pass explicitly for YAC clusters")
	cmd.Flags().IntVar(&dbCleanPort, "db-port", 1688, "Database begin port (for DB cleanup): like yinstall db, non-default port infers yasdb_home/data/log_* and cluster name unless paths explicitly set")

	// YCM 专用 flags
	cmd.Flags().StringVar(&ycmHome, "ycm-home", "/opt/ycm", "YCM home directory ({install_dir}/ycm; for YCM cleanup, default: /opt/ycm)")
	cmd.Flags().StringVar(&ycmInstallDir, "ycm-install-dir", "/opt", "YCM package extract/install root (for YCM cleanup; ycm_home defaults to {dir}/ycm)")
	cmd.Flags().IntVar(&ycmCleanPort, "ycm-port", 9060, "YCM web port: when not default (9060) and --ycm-home/--ycm-install-dir unchanged, infer /opt/ycm_<port>/ycm")
	cmd.Flags().StringVar(&ycmCleanServiceName, "ycm-service-name", "", "systemd unit to remove (default: derived from --ycm-port and --ycm-home)")

	// YMP 专用 flags
	cmd.Flags().StringVar(&ympHome, "ymp-home", "/opt/ymp", "YMP installation directory (for YMP cleanup, default: /opt/ymp)")
	cmd.Flags().IntVar(&ympCleanPort, "ymp-port", 8090, "YMP web port: when not default (8090) and --ymp-home unchanged, infer /opt/ymp_<port>")
	cmd.Flags().StringVar(&ympUser, "ymp-user", "ymp", "YMP user name (for YMP cleanup, default: ymp)")

	cmd.Example = `  # Clean YashanDB on multiple nodes (default type)
  yinstall clean --targets 10.10.10.125,10.10.10.126

  # Clean YashanDB with non-default port (auto-infers yasdb_home_2688 etc.)
  yinstall clean --db-port 2688 --targets 10.10.10.125

  # Single-node YAC cleanup (explicit --yac; shared disks via auto or manual paths)
  yinstall clean -t 10.10.10.125 --yac --clean-yac-disks auto \
    --yasdb-home /data/yashan/yasdb_home/23.4.7.106 --yasdb-data /data/yashan/yasdb_data

  # Clean YCM on single node
  yinstall clean -t ycm --targets 10.10.10.125 --ycm-home /opt/ycm

  # Clean YMP on multiple nodes
  yinstall clean -t ymp --targets 10.10.10.125,10.10.10.126 \
    --ymp-home /opt/ymp`

	return cmd
}

func inferCleanTargetPlatform(cleanType string, flags GlobalFlags) string {
	_ = cleanType
	return inferTargetPlatformFromFlags(flags)
}

// applyCleanPathInference 与 yinstall db 一致：非默认端口且未显式覆盖 flag 时，推断 home/data/log/cluster 路径。
// YCM：与 yinstall ycm 共用 ResolveInstallLayout。YMP：非默认 YMP 端口时推断 /opt/ymp_<port>。
func applyCleanPathInference(cmd *cobra.Command, cleanType string,
	dbPort int,
	yasdbHome, yasdbData, yasdbLog, clusterName *string,
	ycmPort int, ycmHome, ycmInstallDir *string,
	ympPort int, ympHome *string,
) {
	switch cleanType {
	case "db":
		if dbPort != 1688 {
			if !cmd.Flags().Changed("yasdb-home") {
				*yasdbHome = fmt.Sprintf("/data/yashan/yasdb_home_%d", dbPort)
			}
			if !cmd.Flags().Changed("yasdb-data") {
				*yasdbData = fmt.Sprintf("/data/yashan/yasdb_data_%d", dbPort)
			}
			if !cmd.Flags().Changed("yasdb-log") {
				*yasdbLog = fmt.Sprintf("/data/yashan/log_%d", dbPort)
			}
			if !cmd.Flags().Changed("cluster-name") {
				*clusterName = commonos.DefaultDBClusterName(dbPort)
			}
		}
	case "ycm":
		layout := ycmsteps.ResolveInstallLayout(ycmsteps.InstallLayoutInput{
			WebPort:            ycmPort,
			InstallDir:         *ycmInstallDir,
			InstallDirExplicit: cmd.Flags().Changed("ycm-install-dir"),
			YCMHome:            *ycmHome,
			YCMHomeExplicit:    cmd.Flags().Changed("ycm-home"),
		})
		*ycmHome = layout.YCMHome
		*ycmInstallDir = layout.InstallDir
	case "ymp":
		if ympPort != 8090 && !cmd.Flags().Changed("ymp-home") {
			*ympHome = fmt.Sprintf("/opt/ymp_%d", ympPort)
		}
	}
}
