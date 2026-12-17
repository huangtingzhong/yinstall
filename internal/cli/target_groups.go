// target_groups.go - -t / yac 参数的冒号多套语法解析与校验
// 统一规则：单次 flag 内逗号=同一套内多元素，冒号=套间分隔（第 1 套为主、其后为备）；
// 重复 flag 按出现顺序用冒号拼接（BREAKING：旧多 -t 表同集群多节点，现须写单次逗号列表）。

package cli

import (
	"fmt"
	"strings"

	"github.com/yinstall/internal/logging"
)

// ParseColonGroups 将多次 flag 出现按 ":" 拼接后分段、段内按 "," 拆元素。
// 空段或空元素返回错误；无 ":" 时返回单组（逗号已展开，兼容现网扁平写法）。
func ParseColonGroups(items []string) ([][]string, error) {
	trimmed := make([]string, 0, len(items))
	for _, it := range items {
		if s := strings.TrimSpace(it); s != "" {
			trimmed = append(trimmed, s)
		}
	}
	if len(trimmed) == 0 {
		return nil, nil
	}
	return ParseColonGroupsString(strings.Join(trimmed, ":"))
}

// ParseColonGroupsString 解析单个冒号分隔多套串；空串返回 nil。
func ParseColonGroupsString(s string) ([][]string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	var groups [][]string
	for gi, seg := range strings.Split(s, ":") {
		seg = strings.TrimSpace(seg)
		if seg == "" {
			return nil, fmt.Errorf("empty suite segment %d in %q (':' separates suites; avoid empty segments)", gi+1, s)
		}
		elems := make([]string, 0, strings.Count(seg, ",")+1)
		for _, e := range strings.Split(seg, ",") {
			e = strings.TrimSpace(e)
			if e == "" {
				return nil, fmt.Errorf("empty element in suite segment %d of %q", gi+1, s)
			}
			elems = append(elems, e)
		}
		groups = append(groups, elems)
	}
	return groups, nil
}

// FlattenGroups 按书写顺序展平多套为单个元素列表。
func FlattenGroups(groups [][]string) []string {
	out := make([]string, 0, 16)
	for _, g := range groups {
		out = append(out, g...)
	}
	return out
}

// FlattenTargetFlags 供无套语义子命令（ycm/ymp/collect/stressos/om）把 ":" 与 "," 统一按 "," 展开保序。
func FlattenTargetFlags(items []string) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		for _, seg := range strings.Split(it, ":") {
			for _, e := range strings.Split(seg, ",") {
				if e = strings.TrimSpace(e); e != "" {
					out = append(out, e)
				}
			}
		}
	}
	return out
}

// FlattenStandbyVIPsInput 归一 standby --yac-vips 输入（BUG-02）：
// 逗号串与重复 flag 展平为单个 VIP 列表；显式 ':' 套分隔仍拒绝（standby 单套强制）。
func FlattenStandbyVIPsInput(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	for _, it := range raw {
		if strings.Contains(it, ":") {
			return nil, fmt.Errorf("--yac-vips accepts a single-suite value only; write one comma-separated list or repeat the flag (':' suites belong to 'yinstall db')")
		}
	}
	return FlattenTargetFlags(raw), nil
}

// ParseScanNameSuites 解析 --yac-scanname 多套：裸段 "dns" 与下一段合并为 "dns:name"（保留 DNS 模式开关语义）。
// 无 ":" 时原样返回（含 "dns:" 前缀，由调用方按现网逻辑解释）。
func ParseScanNameSuites(raw string) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	if !strings.Contains(raw, ":") {
		return []string{raw}, nil
	}
	segs := strings.Split(raw, ":")
	out := make([]string, 0, len(segs))
	for i := 0; i < len(segs); i++ {
		seg := strings.TrimSpace(segs[i])
		if seg == "" {
			return nil, fmt.Errorf("empty scanname segment in %q", raw)
		}
		if seg == "dns" && i+1 < len(segs) {
			next := strings.TrimSpace(segs[i+1])
			if next == "" {
				return nil, fmt.Errorf("empty scanname after 'dns:' in %q", raw)
			}
			out = append(out, "dns:"+next)
			i++
			continue
		}
		out = append(out, seg)
	}
	return out, nil
}

// ParseDiskPathSuites 解析盘类多套串（--yac-systemdg/--yac-datadg/--yac-archdg）。
// 无 ":" → 单元素结果；有 ":" → 套数须等于 suiteCount 且每段元素须为含 "/" 的纯路径；
// 首段不含 "/" 且串含 ":" → 旧 role 形态 → Error（legacy 已删除）。
func ParseDiskPathSuites(raw, flagName string, suiteCount int) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	if !strings.Contains(raw, ":") {
		if err := validateDiskPathSegment(raw, flagName); err != nil {
			return nil, err
		}
		return []string{raw}, nil
	}
	if first := strings.TrimSpace(raw[:strings.Index(raw, ":")]); !strings.Contains(first, "/") {
		return nil, fmt.Errorf("--%s: legacy 'role:paths' disk syntax was removed; pass pure comma-separated paths and use ':' between suites (e.g. --%s /dev/a,/dev/b:/dev/c,/dev/d)", flagName, flagName)
	}
	segs := strings.Split(raw, ":")
	if suiteCount > 0 && len(segs) != suiteCount {
		return nil, fmt.Errorf("--%s: suite count %d does not match --targets suite count %d", flagName, len(segs), suiteCount)
	}
	for _, seg := range segs {
		if err := validateDiskPathSegment(seg, flagName); err != nil {
			return nil, err
		}
	}
	return segs, nil
}

// validateDiskPathSegment 校验单套盘段：逗号拆分后每个元素非空且含 "/"（纯路径）。
func validateDiskPathSegment(seg, flagName string) error {
	seg = strings.TrimSpace(seg)
	if seg == "" {
		return fmt.Errorf("--%s: empty disk suite segment", flagName)
	}
	for _, d := range strings.Split(seg, ",") {
		d = strings.TrimSpace(d)
		if d == "" {
			return fmt.Errorf("--%s: empty disk path element in %q", flagName, seg)
		}
		if !strings.Contains(d, "/") {
			return fmt.Errorf("--%s: disk path %q must be an absolute path containing '/'", flagName, d)
		}
	}
	return nil
}

// ParseAlignedSuites 解析网段类多套（public-network/scan-ips/inter-cidr/replica-cidr）。
// 无 ":" → 单值复制满 suiteCount 份（缺省沿用主套语义）；有 ":" → 套数对齐否则 Error。
func ParseAlignedSuites(raw, flagName string, suiteCount int) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	if !strings.Contains(raw, ":") {
		if suiteCount <= 0 {
			return []string{raw}, nil
		}
		out := make([]string, suiteCount)
		for i := range out {
			out[i] = raw
		}
		return out, nil
	}
	segs := strings.Split(raw, ":")
	for i, seg := range segs {
		if seg = strings.TrimSpace(seg); seg == "" {
			return nil, fmt.Errorf("--%s: empty suite segment %d in %q", flagName, i+1, raw)
		}
		segs[i] = seg
	}
	if suiteCount > 0 && len(segs) != suiteCount {
		return nil, fmt.Errorf("--%s: suite count %d does not match --targets suite count %d", flagName, len(segs), suiteCount)
	}
	return segs, nil
}

// writeHASuiteParams 多套（wantHA）时写入套上下文与按套参数：host_groups / db_want_ha / yac_group_count
// 与 yac_*_suites 系列；全局现网键同步为主套值（未改造消费者只见主套）。
// 网段类参数缺备段沿用主套并 Warn（澄清 B）；解析失败（套数不齐 / legacy role）返回错误。
func writeHASuiteParams(params map[string]interface{}, groups [][]string, logger *logging.Logger) error {
	if len(groups) < 2 {
		return nil
	}
	warn := func(format string, a ...interface{}) {
		if logger != nil {
			logger.Warn(format, a...)
		}
	}
	joined := make([]string, len(groups))
	for i, g := range groups {
		joined[i] = strings.Join(g, ",")
	}
	params["host_groups"] = joined
	params["db_want_ha"] = true
	params["yac_group_count"] = len(groups)
	params["yac_primary_node_count"] = len(groups[0])
	if len(groups) > 1 {
		params["yac_standby_node_count"] = len(groups[1])
	}
	n := len(groups)

	// 盘三参：含 ":" 按套；无 ":" 同串（全局键即该串，步骤侧回落即可）
	for _, f := range []struct{ raw, key, flag string }{
		{yacSystemDG, "yac_systemdg", "yac-systemdg"},
		{yacDataDG, "yac_datadg", "yac-datadg"},
		{yacArchDG, "yac_archdg", "yac-archdg"},
	} {
		if strings.TrimSpace(f.raw) == "" {
			continue
		}
		suites, err := ParseDiskPathSuites(f.raw, f.flag, n)
		if err != nil {
			return err
		}
		if len(suites) == n {
			params[f.key+"_suites"] = suites
			params[f.key] = suites[0]
		}
	}

	// 网段类：缺备段沿用主 + Warn；显式多段须套数对齐
	for _, f := range []struct{ raw, key, flag string }{
		{yacPublicNetwork, "yac_public_network", "yac-public-network"},
		{yacInterCIDR, "yac_inter_cidr", "yac-inter-cidr"},
		{yacScanIPs, "yac_scan_ips", "yac-scan-ips"},
		{dbReplicaCIDR, "db_replica_cidr", "db-replica-cidr"},
	} {
		if strings.TrimSpace(f.raw) == "" {
			continue
		}
		suites, err := ParseAlignedSuites(f.raw, f.flag, n)
		if err != nil {
			return err
		}
		if len(suites) == n {
			if !strings.Contains(f.raw, ":") {
				warn("--%s has a single value; all %d suites inherit %q (pass ':'-separated suites to override)", f.flag, n, f.raw)
			}
			params[f.key+"_suites"] = suites
			params[f.key] = suites[0]
		}
	}

	// VIPs：按套拆分；现网键归一为主套列表（StringArray 不再预切逗号）。HA+vip 的强制多套在 C-009 拦截
	if len(yacVIPs) > 0 {
		vg, err := ParseColonGroups(yacVIPs)
		if err != nil {
			return fmt.Errorf("invalid --yac-vips: %w", err)
		}
		switch {
		case len(vg) == n:
			vs := make([]string, n)
			for i, g := range vg {
				vs[i] = strings.Join(g, ",")
			}
			params["yac_vips_suites"] = vs
			params["yac_vips"] = vg[0]
		case len(vg) == 1:
			warn("--yac-vips has a single-suite value; HA with vip access mode requires one VIP list per ':' suite")
			params["yac_vips"] = vg[0]
		}
	}

	// scanname：按套（裸段 dns 已与下一段合并）
	if strings.TrimSpace(yacScanName) != "" {
		sn, err := ParseScanNameSuites(yacScanName)
		if err != nil {
			return fmt.Errorf("invalid --yac-scanname: %w", err)
		}
		if len(sn) == n {
			params["yac_scanname_suites"] = sn
			params["yac_scanname"] = sn[0]
		} else if len(sn) == 1 {
			warn("--yac-scanname has a single value; all %d suites inherit %q (pass ':'-separated suites to override)", n, sn[0])
			params["yac_scanname"] = sn[0]
		}
	}
	return nil
}

// ExpectedDBNodeCount 返回 --db-nodes 显式校验的期望节点数：
// YAC HA 用主套节点数 Np（与 gen --node 推导一致，非 flatten 主机总数）；
// 其余拓扑（单机 / SE HA 每套 1 IP 时 flat==套数）用 flatten 主机数，与 se gen --node 一致。
// 供 db.go RunE 与 test/go/cli 单测共用（审核整改 F1：公式单点化，禁止测试重述公式）。
func ExpectedDBNodeCount(isYACMode bool, primaryGroupCount, flatTargets int) int {
	if isYACMode {
		return primaryGroupCount
	}
	return flatTargets
}

// ValidateHAStandbyNodeLimit YAC HA：备套节点数 Ns 不得超过主套 Np（yasboot 拒绝 Ns>Np）。
func ValidateHAStandbyNodeLimit(primary []string, standbys [][]string) error {
	if len(standbys) > 0 && len(standbys[0]) > len(primary) {
		return fmt.Errorf("standby suite node count Ns=%d must not exceed primary suite Np=%d (yasboot rejects Ns>Np; e.g. '-t p:s1,s2 --yac' is invalid, use '-t p:s --yac' or a multi-node primary)", len(standbys[0]), len(primary))
	}
	return nil
}

// ValidateHATargetGroups 校验多套 -t 结构：各套非空、展平无重复 IP、备套节点数彼此相等。
// 返回主套与备套列表；Ns<=Np 与 SE HA 每套 1 IP 由调用方按拓扑判定。
func ValidateHATargetGroups(groups [][]string) (primary []string, standbys [][]string, err error) {
	if len(groups) == 0 {
		return nil, nil, nil
	}
	seen := make(map[string]bool)
	for gi, g := range groups {
		if len(g) == 0 {
			return nil, nil, fmt.Errorf("suite %d of --targets is empty", gi+1)
		}
		for _, ip := range g {
			if seen[ip] {
				return nil, nil, fmt.Errorf("duplicate target host %q across --targets suites", ip)
			}
			seen[ip] = true
		}
	}
	primary = groups[0]
	standbys = groups[1:]
	if len(standbys) > 0 {
		n := len(standbys[0])
		for i, s := range standbys {
			if len(s) != n {
				return nil, nil, fmt.Errorf("standby suite node counts must be equal (yasboot --standby-node is a single value); suite 2 has %d but suite %d has %d", n, i+2, len(s))
			}
		}
	}
	return primary, standbys, nil
}
