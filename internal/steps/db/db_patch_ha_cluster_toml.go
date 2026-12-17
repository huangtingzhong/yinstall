// db_patch_ha_cluster_toml.go - 安装期 HA 备组 toml 补齐（§5.6）
// package ce gen 只写主组 public_network/scan_port/scanname/节点 vip；备组缺键须 insert（§13.3 探针）。
// gen 失败/patch 失败均禁止 install/deploy；patch 幂等（二次 patch 字节一致，A17）。

package db

import (
	"fmt"
	"path"
	"regexp"
	"strings"

	commonos "github.com/yinstall/internal/common/os"
	"github.com/yinstall/internal/runner"
	ossteps "github.com/yinstall/internal/steps/os"
)

// InstallHAPatchOpt 安装期 HA patch 输入（按套数组，第 0 套=主套）。
// 盘路径与 inter 网段：备套与主套相同时传 nil/空（只补键不改值，A8 同路径语义）。
type InstallHAPatchOpt struct {
	AccessMode    string     // vip/scan/direct
	PublicNetwork []string   // 每套公网网段（缺段已在 CLI 复制满套）
	ScanName      []string   // 每套 scanname（dns: 前缀已剥；scan 模式使用）
	VIPs          [][]string // 每套 VIP（vip 模式；元素可裸 IP，落盘 ip/prefix）
	// 盘路径（每套列表）；Primary* 为主套列表，用于异路径时的逐盘 token 改写
	SystemDisks, DataDisks, ArchDisks                      [][]string
	PrimarySystemDisks, PrimaryDataDisks, PrimaryArchDisks []string
	InterCIDRs                                             []string // 每套 inter 网段；与主套不同时按前缀映射改写备组/备 host 的 inter 地址
	ReplicaCIDRs                                           []string // 每套 replica 网段（--db-replica-cidr）；规则同 inter（§5.6#5）
}

var (
	haGroupHeaderRe = regexp.MustCompile(`(?m)^\s*\[\[group\]\]\s*$`)
	haNodeHeaderRe  = regexp.MustCompile(`(?m)^\s*\[\[group\.node\]\]\s*$`)
	haHostHeaderRe  = regexp.MustCompile(`(?m)^\s*\[\[host\]\]\s*$`)
	// yasboot / 官方示例为 scan_port = "1688"（带引号）；旧 fixture 可能无引号
	haScanPortRe = regexp.MustCompile(`(?m)^\s*scan_port\s*=\s*"?(\d+)"?\s*$`)
)

// PatchInstallHAClusterTOML 对 ce gen 主 toml 的第 2..G 个 [[group]] 补齐备组字段（纯函数，幂等）：
// vip 模式 insert public_network/scan_port + 每节点 vip；scan 模式再加 scanname；
// direct 模式镜像主组已有的公网类字段；盘路径异套时逐 token 改写；inter 网段不同时前缀映射改写。
// [[host]] 段不并入末组（否则 mapSuiteCIDRPrefix 会误改主套 host inter）；host 段原样拼回，
// 由 PatchInstallHAHostsTOML / Action 按套改写。
func PatchInstallHAClusterTOML(raw string, opt InstallHAPatchOpt) (string, error) {
	heads := haGroupHeaderRe.FindAllStringIndex(raw, -1)
	if len(heads) < 2 {
		return raw, nil
	}
	scanPort := ""
	if m := haScanPortRe.FindStringSubmatch(raw); m != nil {
		scanPort = m[1]
	}
	mode := strings.ToLower(strings.TrimSpace(opt.AccessMode))
	if mode == "" {
		mode = "vip"
	}

	// 组块截止到首个 [[host]]，避免末组吞掉全量 host 段
	groupEnd := len(raw)
	if hl := haHostHeaderRe.FindStringIndex(raw); hl != nil {
		groupEnd = hl[0]
	}

	var out strings.Builder
	out.WriteString(raw[:heads[0][0]])
	for i := 0; i < len(heads); i++ {
		end := groupEnd
		if i+1 < len(heads) && heads[i+1][0] < groupEnd {
			end = heads[i+1][0]
		}
		block := raw[heads[i][0]:end]
		if i > 0 {
			patched, err := patchHAGroupBlock(block, i, opt, mode, scanPort)
			if err != nil {
				return raw, err
			}
			block = patched
		}
		out.WriteString(block)
	}
	if groupEnd < len(raw) {
		out.WriteString(raw[groupEnd:])
	}
	return out.String(), nil
}

// patchHAGroupBlock 补齐单个备组块。
func patchHAGroupBlock(block string, suiteIdx int, opt InstallHAPatchOpt, mode, scanPort string) (string, error) {
	pub := suiteValue(opt.PublicNetwork, suiteIdx)
	switch mode {
	case "vip":
		if pub != "" {
			block = upsertHATopKey(block, "public_network", fmt.Sprintf("%q", pub))
		}
		if scanPort != "" {
			block = upsertHATopKey(block, "scan_port", fmt.Sprintf("%q", scanPort))
		}
		block = upsertHANodeVIPs(block, suiteValue2D(opt.VIPs, suiteIdx), pub)
	case "scan":
		if pub != "" {
			block = upsertHATopKey(block, "public_network", fmt.Sprintf("%q", pub))
		}
		if scanPort != "" {
			block = upsertHATopKey(block, "scan_port", fmt.Sprintf("%q", scanPort))
		}
		if sn := suiteValue(opt.ScanName, suiteIdx); sn != "" {
			block = upsertHATopKey(block, "scanname", fmt.Sprintf("%q", sn))
		}
	default: // direct：镜像主组已有公网类字段（有则同步值，无则不加 VIP 要求）
		if pub != "" {
			block = upsertHATopKey(block, "public_network", fmt.Sprintf("%q", pub))
		}
	}
	// 异路径盘：逐 token 改写（key 无关、幂等：二次运行主套 token 已不存在）
	block = replaceDiskTokens(block,
		opt.PrimarySystemDisks, suiteValue2D(opt.SystemDisks, suiteIdx),
		opt.PrimaryDataDisks, suiteValue2D(opt.DataDisks, suiteIdx),
		opt.PrimaryArchDisks, suiteValue2D(opt.ArchDisks, suiteIdx))
	// 异 inter / replica 网段：前缀映射（保持 gen 逐节点分配顺序；§5.6#5 replica 同 inter）
	if suiteIdx > 0 {
		block = mapSuiteCIDRPrefix(block, opt.InterCIDRs, suiteIdx)
		block = mapSuiteCIDRPrefix(block, opt.ReplicaCIDRs, suiteIdx)
	}
	return block, nil
}

// mapSuiteCIDRPrefix 备套 CIDR 与主套不同时，将块内主套主机前缀替换为备套前缀。
func mapSuiteCIDRPrefix(block string, cidrs []string, suiteIdx int) string {
	ic := suiteValue(cidrs, suiteIdx)
	prim := suiteValue(cidrs, 0)
	if ic == "" || prim == "" || ic == prim {
		return block
	}
	return strings.ReplaceAll(block, cidrHostPrefix(prim), cidrHostPrefix(ic))
}

// haGroupNestedRe 匹配组内首个嵌套表头（[group.config] / [[group.diskgroup]] / [[group.node]] 等）。
// 备组 gen 常把 diskgroup 写在 node 之前；若插到 [[group.node]] 前，键会落到 diskgroup 子表，
// yasboot 读不到 group.public_network → VIP "no network configured"。
var haGroupNestedRe = regexp.MustCompile(`(?m)^\s*\[+group\.`)

// upsertHATopKey 在组顶层标量区末尾（首个嵌套 [group.*]/[[group.*]] 之前）insert；
// 已有同名键则先删再插（避免误改嵌套表内错位键，幂等）。
func upsertHATopKey(block, key, value string) string {
	re := regexp.MustCompile(`(?m)^\s*` + regexp.QuoteMeta(key) + `\s*=.*\n?`)
	block = re.ReplaceAllString(block, "")
	loc := haGroupHeaderRe.FindStringIndex(block)
	if loc == nil {
		return block
	}
	insertAt := len(block)
	if nl := haGroupNestedRe.FindStringIndex(block[loc[1]:]); nl != nil {
		insertAt = loc[1] + nl[0]
	}
	return block[:insertAt] + "  " + key + " = " + value + "\n" + block[insertAt:]
}

// upsertHANodeVIPs 为组内每个 [[group.node]] insert/replace vip（套内与节点一一对应，ip/prefix 落盘）。
func upsertHANodeVIPs(block string, vips []string, publicNetwork string) string {
	if len(vips) == 0 {
		return block
	}
	heads := haNodeHeaderRe.FindAllStringIndex(block, -1)
	if len(heads) == 0 {
		return block
	}
	var out strings.Builder
	out.WriteString(block[:heads[0][0]])
	for i := 0; i < len(heads); i++ {
		end := len(block)
		if i+1 < len(heads) {
			end = heads[i+1][0]
		}
		seg := block[heads[i][0]:end]
		if i < len(vips) {
			vipVal := FormatVIPListForCeGen([]string{vips[i]}, publicNetwork, "")
			if vipVal != "" {
				re := regexp.MustCompile(`(?m)^(\s*)vip\s*=.*$`)
				if re.MatchString(seg) {
					seg = re.ReplaceAllString(seg, "${1}vip = "+fmt.Sprintf("%q", vipVal))
				} else {
					seg = seg[:heads[i][1]-heads[i][0]] + "\n    vip = " + fmt.Sprintf("%q", vipVal) + seg[heads[i][1]-heads[i][0]:]
				}
			}
		}
		out.WriteString(seg)
	}
	return out.String()
}

// replaceDiskTokens 主套盘 token → 备套盘 token 逐个替换（顺序对应；空/等长同值跳过）。
func replaceDiskTokens(block string, pSys, sSys, pData, sData, pArch, sArch []string) string {
	swap := func(pri, cur []string) {
		if len(pri) == 0 || len(cur) != len(pri) {
			return
		}
		for i := range pri {
			if pri[i] != cur[i] {
				block = strings.ReplaceAll(block, pri[i], cur[i])
			}
		}
	}
	swap(pSys, sSys)
	swap(pData, sData)
	swap(pArch, sArch)
	return block
}

// PatchInstallHAHostsTOML 备套 host 块的盘路径/inter 前缀改写（块归属按套内 IP 出现判定）。
// 识别不到 [[host]] 块时原样返回（真机 A15 校验形态）。
func PatchInstallHAHostsTOML(raw string, opt InstallHAPatchOpt, suiteHosts [][]string) string {
	heads := haHostHeaderRe.FindAllStringIndex(raw, -1)
	if len(heads) == 0 {
		return raw
	}
	var out strings.Builder
	out.WriteString(raw[:heads[0][0]])
	for i := 0; i < len(heads); i++ {
		end := len(raw)
		if i+1 < len(heads) {
			end = heads[i+1][0]
		}
		block := raw[heads[i][0]:end]
		for k := 1; k < len(suiteHosts); k++ {
			// hosts.toml 有 ip=；集群 toml 的 [[host]] 常只有 inter_ip — 用末段对齐套内公网 IP
			if !blockContainsAnyIP(block, suiteHosts[k]) && !blockMatchesSuiteByLastOctet(block, suiteHosts[k]) {
				continue
			}
			block = replaceDiskTokens(block,
				opt.PrimarySystemDisks, suiteValue2D(opt.SystemDisks, k),
				opt.PrimaryDataDisks, suiteValue2D(opt.DataDisks, k),
				opt.PrimaryArchDisks, suiteValue2D(opt.ArchDisks, k))
			block = mapSuiteCIDRPrefix(block, opt.InterCIDRs, k)
			block = mapSuiteCIDRPrefix(block, opt.ReplicaCIDRs, k)
		}
		out.WriteString(block)
	}
	return out.String()
}

// blockContainsAnyIP 判断 TOML 块中是否出现套内任一 host IP（带引号形态）。
func blockContainsAnyIP(block string, ips []string) bool {
	for _, ip := range ips {
		if strings.Contains(block, fmt.Sprintf("%q", ip)) {
			return true
		}
	}
	return false
}

// blockMatchesSuiteByLastOctet 用块内 IPv4 末段与套内公网 IP 末段对齐（集群 toml [[host]] 无 ip= 时）。
func blockMatchesSuiteByLastOctet(block string, ips []string) bool {
	want := map[string]bool{}
	for _, ip := range ips {
		if o := hostIPv4LastOctet(ip); o != "" {
			want[o] = true
		}
	}
	if len(want) == 0 {
		return false
	}
	re := regexp.MustCompile(`\b\d{1,3}(\.\d{1,3}){3}\b`)
	for _, m := range re.FindAllString(block, -1) {
		if want[hostIPv4LastOctet(m)] {
			return true
		}
	}
	return false
}

// cidrHostPrefix 取网段的主机地址前缀（"10.10.234.0/24" → "10.10.234."），供 inter 地址前缀映射。
func cidrHostPrefix(cidr string) string {
	cidr = strings.TrimSpace(cidr)
	if i := strings.Index(cidr, "/"); i > 0 {
		cidr = cidr[:i]
	}
	if j := strings.LastIndex(cidr, "."); j > 0 {
		return cidr[:j+1]
	}
	return cidr
}

func suiteValue(v []string, idx int) string {
	if idx < 0 || idx >= len(v) {
		return ""
	}
	return strings.TrimSpace(v[idx])
}

func suiteValue2D(v [][]string, idx int) []string {
	if idx < 0 || idx >= len(v) {
		return nil
	}
	return v[idx]
}

// stepPatchHAClusterTOML 安装期 HA patch 步骤（gen 之后、install 之前注册）。
// 失败 → 本步失败，禁止后续 install/deploy（§5.6-6）；幂等重跑安全（A17）。
func stepPatchHAClusterTOML() *runner.Step {
	return &runner.Step{
		Name:        "Patch HA Cluster TOML",
		Description: "Patch standby groups in install-time HA cluster toml (vip/scanname/public_network/scan_port/per-suite disks)",
		Tags:        []string{"db", "yac", "ha", "toml"},
		Optional:    true,

		PreCheck: func(ctx *runner.StepContext) error {
			if !ctx.GetParamBool("yac_mode", false) || !ctx.GetParamBool("db_want_ha", false) {
				return fmt.Errorf("not in YAC HA mode (':'-separated --targets), skipping install-time HA toml patch")
			}
			return nil
		},

		Action: func(ctx *runner.StepContext) error {
			dbLogPhase(ctx, "plan", "Patch install-time HA cluster toml")
			stageDir := ctx.GetParamString("db_stage_dir", "/home/yashan/install")
			clusterName := ctx.GetParamString("db_cluster_name", "yashandb")
			configPath := path.Join(stageDir, clusterName+".toml")
			hostsPath := path.Join(stageDir, "hosts.toml")

			opt, suiteHosts, err := buildInstallHAPatchOpt(ctx)
			if err != nil {
				return err
			}

			raw, err := readRemoteTextFile(ctx, configPath)
			if err != nil {
				return fmt.Errorf("read %s: %w", configPath, err)
			}
			patched, err := PatchInstallHAClusterTOML(raw, opt)
			if err != nil {
				return fmt.Errorf("patch cluster toml: %w", err)
			}
			again, err := PatchInstallHAClusterTOML(patched, opt)
			if err != nil || again != patched {
				return fmt.Errorf("patch cluster toml is not idempotent (second pass changed output)")
			}
			// 集群 toml 内嵌 [[host]]：按套改写（与 hosts.toml 同规则；末组不再吞 host）
			if hl := haHostHeaderRe.FindStringIndex(patched); hl != nil {
				hostPatched := PatchInstallHAHostsTOML(patched[hl[0]:], opt, suiteHosts)
				patched = patched[:hl[0]] + hostPatched
			}
			if patched != raw {
				if err := writeRemoteTextViaUpload(ctx, configPath, patched); err != nil {
					return fmt.Errorf("write patched %s: %w", configPath, err)
				}
				ctx.Logger.Info("Patched standby groups in %s (public_network/scan_port%s/node vip + per-suite disks)", configPath, scanModeSuffix(opt.AccessMode))
				dbLogPhase(ctx, "patch-ha-done", fmt.Sprintf("groups=%d", len(suiteHosts)))
			} else {
				ctx.Logger.Info("Cluster toml already patched (idempotent skip): %s", configPath)
				dbLogPhase(ctx, "patch-ha-skip", "already_patched")
			}

			// hosts.toml：备套 host 块的盘/inter 改写（同路径时为 no-op）
			if hostsRaw, herr := readRemoteTextFile(ctx, hostsPath); herr == nil {
				hostsPatched := PatchInstallHAHostsTOML(hostsRaw, opt, suiteHosts)
				if hostsPatched != hostsRaw {
					if werr := writeRemoteTextViaUpload(ctx, hostsPath, hostsPatched); werr != nil {
						return fmt.Errorf("write patched %s: %w", hostsPath, werr)
					}
					ctx.Logger.Info("Patched standby host blocks in %s (per-suite disks/inter)", hostsPath)
				}
			}

			// 异 inter/replica 网段：映射地址装前 ping（§9#38 / §5.6#5：占用严格 Error）
			if err := pingSuiteMappedCIDRAddresses(ctx, suiteHosts, opt.InterCIDRs, "yac-inter-cidr", "inter"); err != nil {
				return err
			}
			if err := pingSuiteMappedCIDRAddresses(ctx, suiteHosts, opt.ReplicaCIDRs, "db-replica-cidr", "replica"); err != nil {
				return err
			}
			return nil
		},

		PostCheck: func(ctx *runner.StepContext) error {
			if !ctx.GetParamBool("yac_mode", false) || !ctx.GetParamBool("db_want_ha", false) {
				return nil
			}
			stageDir := ctx.GetParamString("db_stage_dir", "/home/yashan/install")
			clusterName := ctx.GetParamString("db_cluster_name", "yashandb")
			raw, err := readRemoteTextFile(ctx, path.Join(stageDir, clusterName+".toml"))
			if err != nil {
				return err
			}
			heads := haGroupHeaderRe.FindAllStringIndex(raw, -1)
			if len(heads) < 2 {
				return fmt.Errorf("expected >=2 [[group]] blocks after HA patch, got %d", len(heads))
			}
			// 与 Patch 一致：组块截止到首个 [[host]]，避免末组吞 host 导致假绿
			groupEnd := len(raw)
			if hl := haHostHeaderRe.FindStringIndex(raw); hl != nil {
				groupEnd = hl[0]
			}
			mode := strings.ToLower(strings.TrimSpace(ctx.GetParamString("yac_access_mode", "vip")))
			for i := 1; i < len(heads); i++ {
				end := groupEnd
				if i+1 < len(heads) && heads[i+1][0] < groupEnd {
					end = heads[i+1][0]
				}
				block := raw[heads[i][0]:end]
				switch mode {
				case "vip":
					if !strings.Contains(block, "public_network") || !strings.Contains(block, "vip") || !haScanPortRe.MatchString(block) {
						return fmt.Errorf("standby group %d missing public_network/scan_port/vip after patch", i+1)
					}
				case "scan":
					if !strings.Contains(block, "public_network") || !strings.Contains(block, "scanname") || !haScanPortRe.MatchString(block) {
						return fmt.Errorf("standby group %d missing public_network/scan_port/scanname after patch", i+1)
					}
				}
			}
			return nil
		},
	}
}

func scanModeSuffix(accessMode string) string {
	if strings.ToLower(strings.TrimSpace(accessMode)) == "scan" {
		return "/scanname"
	}
	return ""
}

// buildInstallHAPatchOpt 从 params 组装 patch 输入（缺段沿用主套；scanname 剥 dns: 前缀）。
func buildInstallHAPatchOpt(ctx *runner.StepContext) (InstallHAPatchOpt, [][]string, error) {
	groups := ossteps.HostGroupsFromParams(ctx.Params)
	if len(groups) < 2 {
		return InstallHAPatchOpt{}, nil, fmt.Errorf("host_groups missing for install-time HA patch")
	}
	n := len(groups)
	opt := InstallHAPatchOpt{
		AccessMode:    ctx.GetParamString("yac_access_mode", "vip"),
		InterCIDRs:    stringSuitesOrPrimary(ctx.Params, "yac_inter_cidr", n),
		ReplicaCIDRs:  stringSuitesOrPrimary(ctx.Params, "db_replica_cidr", n),
		PublicNetwork: stringSuitesOrPrimary(ctx.Params, "yac_public_network", n),
	}
	// scanname：剥 dns: 前缀（DNS 模式由服务器侧承担，toml 只写名字）
	sn := stringSuitesOrPrimary(ctx.Params, "yac_scanname", n)
	for i := range sn {
		sn[i] = strings.TrimPrefix(strings.TrimSpace(sn[i]), "dns:")
	}
	opt.ScanName = sn

	// vips 按套
	if raw, ok := ctx.Params["yac_vips_suites"].([]string); ok && len(raw) == n {
		opt.VIPs = make([][]string, n)
		for i, s := range raw {
			for _, v := range strings.Split(s, ",") {
				if v = strings.TrimSpace(v); v != "" {
					opt.VIPs[i] = append(opt.VIPs[i], v)
				}
			}
		}
	}

	// 盘：主套=全局键；备套=按套键（缺省沿用主套 → 传 nil 保持同串）
	opt.PrimarySystemDisks = diskListOf(ctx.GetParamString("yac_systemdg", ""))
	opt.PrimaryDataDisks = diskListOf(ctx.GetParamString("yac_datadg", ""))
	opt.PrimaryArchDisks = diskListOf(ctx.GetParamString("yac_archdg", ""))
	opt.SystemDisks = perSuiteDisks(ctx.Params, "yac_systemdg", n, opt.PrimarySystemDisks)
	opt.DataDisks = perSuiteDisks(ctx.Params, "yac_datadg", n, opt.PrimaryDataDisks)
	opt.ArchDisks = perSuiteDisks(ctx.Params, "yac_archdg", n, opt.PrimaryArchDisks)
	return opt, groups, nil
}

// stringSuitesOrPrimary 读 <key>_suites；缺失或长度不符时用全局键（主套值）复制满套。
func stringSuitesOrPrimary(params map[string]interface{}, key string, n int) []string {
	if suites, ok := params[key+"_suites"].([]string); ok && len(suites) == n {
		return suites
	}
	v, _ := params[key].(string)
	if strings.TrimSpace(v) == "" {
		return nil
	}
	out := make([]string, n)
	for i := range out {
		out[i] = v
	}
	return out
}

// perSuiteDisks 按套盘列表；无按套键或与主套同串 → nil（token 改写跳过）。
func perSuiteDisks(params map[string]interface{}, key string, n int, primary []string) [][]string {
	suites, ok := params[key+"_suites"].([]string)
	if !ok || len(suites) != n {
		return nil
	}
	out := make([][]string, n)
	sameAsPrimary := true
	for i := range suites {
		out[i] = diskListOf(suites[i])
		if strings.Join(out[i], ",") != strings.Join(primary, ",") {
			sameAsPrimary = false
		}
	}
	if sameAsPrimary {
		return nil
	}
	return out
}

func diskListOf(dgStr string) []string {
	dg, err := ParseYACDiskGroup(dgStr)
	if err != nil || dg == nil {
		return nil
	}
	return dg.Disks
}

// pingSuiteMappedCIDRAddresses 备套网段与主套不同时，对 toml 中该备套前缀地址做占用检查。
// 备套节点自身 NIC 上的映射地址（公网末段 → 备套 CIDR）视为合法占用，跳过 ping；
// 其它地址（例如末组吞 host 误改出的主套 235.182）若 ping 通则 Error（§5.6#5）。
func pingSuiteMappedCIDRAddresses(ctx *runner.StepContext, suiteHosts [][]string, cidrs []string, flagName, kind string) error {
	prim := suiteValue(cidrs, 0)
	if prim == "" {
		return nil
	}
	hosts := HostExecsFromStepContext(ctx)
	prefixReCache := map[string]*regexp.Regexp{}
	for k := 1; k < len(suiteHosts); k++ {
		ic := suiteValue(cidrs, k)
		if ic == "" || ic == prim {
			continue
		}
		suiteExecs := c001HostsInSet(hosts, suiteHosts[k])
		if len(suiteExecs) == 0 {
			return fmt.Errorf("suite %d has no reachable hosts for %s address check", k+1, kind)
		}
		pfx := cidrHostPrefix(ic)
		re, ok := prefixReCache[pfx]
		if !ok {
			re = regexp.MustCompile(regexp.QuoteMeta(pfx) + `\d{1,3}`)
			prefixReCache[pfx] = re
		}
		// 备套节点自身应持有的映射地址：前缀 + 公网 IP 末段
		own := map[string]bool{}
		for _, hip := range suiteHosts[k] {
			if o := hostIPv4LastOctet(hip); o != "" {
				own[pfx+o] = true
			}
		}
		stageDir := ctx.GetParamString("db_stage_dir", "/home/yashan/install")
		clusterName := ctx.GetParamString("db_cluster_name", "yashandb")
		raw, err := readRemoteTextFile(ctx, path.Join(stageDir, clusterName+".toml"))
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, addr := range re.FindAllString(raw, -1) {
			if seen[addr] {
				continue
			}
			seen[addr] = true
			if own[addr] {
				ctx.Logger.Info("Suite %d %s address %s is suite host NIC (ok)", k+1, kind, addr)
				continue
			}
			inUse, perr := commonos.PingFromHost(&pingExecutorAdapter{e: suiteExecs[0].Executor}, addr)
			if perr != nil {
				return fmt.Errorf("suite %d: failed to check %s address %s: %w", k+1, kind, addr, perr)
			}
			if inUse {
				return fmt.Errorf("suite %d: %s address %s (from cidr %s) is already in use; free it or adjust --%s suite %d", k+1, kind, addr, ic, flagName, k+1)
			}
			ctx.Logger.Info("Suite %d %s address %s is free", k+1, kind, addr)
		}
	}
	return nil
}

// hostIPv4LastOctet 取 IPv4 末段（"10.10.10.192" → "192"）；非 IPv4 返回空。
func hostIPv4LastOctet(ip string) string {
	ip = strings.TrimSpace(ip)
	if j := strings.LastIndex(ip, "."); j >= 0 && j+1 < len(ip) {
		return ip[j+1:]
	}
	return ""
}
