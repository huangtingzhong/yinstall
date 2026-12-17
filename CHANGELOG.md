# Changelog

本文件记录 yinstall 的用户可见变更。日常开发请写入 `[Unreleased]`；发版时由 `./build.sh --release` 自动归入对应 CalVer 章节，并写入 git tag / GitLab Release 说明。

## [Unreleased]

### Added

- 安装期主备同装（`-t` 冒号多套）：`yinstall db -t 主:备[:…]` 一次带出 SE HA（`se gen --node 套数`）与 YAC HA（`ce gen --group/--node/--standby-node` + 安装期备组 toml patch，幂等可重跑）；OS 盘/udev/multipath/C-001/C-012/自动发现按套（备套盘无需在主机可见，禁止跨套混盘）；HA + vip 模式 `--yac-vips` 必须按套显式（禁止 auto-gen，逐套从套内首节点 ping 校验）；`os`/`clean` 同套语义（clean 备套先、主套后），`standby` 强制单套，`ycm`/`ymp`/`collect`/`stressos`/`om` 将 `:` 按逗号展平
- `--yac-inter-cidr` / `--db-replica-cidr` / `--yac-public-network` / `--yac-scan-ips` / `--yac-scanname` 支持 `:` 多套（缺备段沿用主套并 Warn；备套 inter 网段与主不同时装前逐地址 ping 校验，占用即报错）
- 失败无套级自动回滚：用现有 `yinstall clean` 手工清理（多套时按备套先、主套后解析 `-t`）

### Changed

- **BREAKING** 重复 `-t` 按出现顺序用 `:` 拼接为多套（`-t 125 -t 126` 现为 SE 一主一备，不再等同 `-t 125,126`）；同一集群多节点请写单次逗号列表
- **BREAKING** 盘参 legacy `role:/dev/...` 前缀删除（如 `--yac-systemdg SYSTEM:/dev/sda` 直接 Error，请改纯路径；`:` 仅表示套间分隔）
- 安装 Summary 与步骤日志按拓扑区分 standalone / SE HA / YAC / YAC HA；SE HA 多主机不再被 `len(hosts)>1` 误判为 YAC（yasql 连接与集群重启日志修正）
- local yum repo 判定由「文件存在即跳过」改为与 HTTP 相同的内容比较（错误内容会纠正）

### Fixed

- 包依赖/工具安装：按逻辑名 Resolve（如 EL8/openEuler/麒麟上 `dstat`→`pcp-system-tools`），满足判定认 RPM Provides，避免假 missing 误触发 ISO 上传
- HTTP/local yum repo 按内容幂等写入：同内容不再重复 `printf` 覆盖；内容变化或缺文件时才写
- `standby --precheck`：缺尚未生成的 `*_add.toml` 时不再在 Add Standby Instance 硬失败（与 Generate Expansion Config 文案对齐 skip 匹配）

## [26.10.0] - 2026-10-30

### Added

- CalVer 版本号 `YY.MM.PATCH`（发版自动递增，日常构建为 `…+dev`）
- `scripts/creds.sh`：GitLab API token 存 macOS 钥匙串，供 `build.sh --release` 使用
- 发版流程与 CHANGELOG 联动（本版说明进 tag / Release，历史留在本文件）

### Changed

- 版本号由时间戳改为 CalVer；发版入口统一为 `./build.sh --release`（GitLab / git-tools）
- 发版产物展示将 `darwin` 改为 `MacOS`（如 `yinstall_MacOS_arm64`；编译仍用 `GOOS=darwin`）
- sysctl 统一写入 `/etc/sysctl.conf` 托管块；移除 `--os-sysctl-mode` 与 drop-in 双写

### Fixed

