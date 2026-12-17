package os

import (
	"strings"

	commonos "github.com/yinstall/internal/common/os"
	"github.com/yinstall/internal/runner"
)

// GetDiskWWID 获取磁盘的 WWID（兼容性包装）
func GetDiskWWID(ctx *runner.StepContext, disk string) (string, error) {
	return commonos.GetDiskWWID(ctx, disk)
}

// IsMultipathDisk 检查磁盘是否为多路径设备（兼容性包装）
func IsMultipathDisk(disk string) bool {
	return commonos.IsMultipathDisk(disk)
}

// HostGroupsFromParams 读取 host_groups 参数（每套为逗号 join 串）；无键返回 nil（单套现网）。
// os 与 db 域按套步骤共用（多套 HA：第 1 套主、其后备）。
func HostGroupsFromParams(params map[string]interface{}) [][]string {
	raw, _ := params["host_groups"].([]string)
	if len(raw) == 0 {
		return nil
	}
	groups := make([][]string, 0, len(raw))
	for _, seg := range raw {
		var g []string
		for _, e := range strings.Split(seg, ",") {
			if e = strings.TrimSpace(e); e != "" {
				g = append(g, e)
			}
		}
		groups = append(groups, g)
	}
	return groups
}

// SuiteHostsFromParams 按套返回 host 名子集；无 host_groups 时返回单个全员套（现网行为）。
func SuiteHostsFromParams(params map[string]interface{}, all []string) [][]string {
	if groups := HostGroupsFromParams(params); len(groups) > 0 {
		return groups
	}
	if len(all) == 0 {
		return nil
	}
	return [][]string{all}
}

// SuiteIndexForHost 返回 host 所在套下标；未知返回 -1（回落全局参数）。
func SuiteIndexForHost(params map[string]interface{}, host string) int {
	for i, g := range HostGroupsFromParams(params) {
		for _, h := range g {
			if h == host {
				return i
			}
		}
	}
	return -1
}

// HostSuiteIndex 从步骤上下文取当前主机套下标（per-host 步骤由 runner 注入 host_suite_idx）；未知 -1。
func HostSuiteIndex(ctx *runner.StepContext) int {
	if ctx == nil {
		return -1
	}
	if v, ok := ctx.Results["host_suite_idx"].(int); ok {
		return v
	}
	return -1
}

// SuiteParamString 按套取参数：idx>=0 时优先 <key>_suites[idx]（非空），否则回落全局 <key>。
// 多套下全局键只保存主套值，未改造消费者（gen/旧校验）读到的是主套。
func SuiteParamString(params map[string]interface{}, key string, idx int) string {
	if idx >= 0 {
		if suites, ok := params[key+"_suites"].([]string); ok && idx < len(suites) && strings.TrimSpace(suites[idx]) != "" {
			return suites[idx]
		}
	}
	s, _ := params[key].(string)
	return s
}

// SuiteDGDiskStrings 当前主机所在套的 systemdg/datadg/archdg 串（多套按 host_suite_idx 选套；无套上下文回落全局键）。
func SuiteDGDiskStrings(ctx *runner.StepContext) (string, string, string) {
	idx := HostSuiteIndex(ctx)
	return SuiteParamString(ctx.Params, "yac_systemdg", idx),
		SuiteParamString(ctx.Params, "yac_datadg", idx),
		SuiteParamString(ctx.Params, "yac_archdg", idx)
}

// UpdateSuiteDGParams 双写盘参：idx==0（主套）或单套（idx<0）时同步全局键；idx>=0 时写 <key>_suites[idx]。
// 改写盘参的步骤（B-021 发现、C-012 mapper 改写）必须经此收口，避免全局键与按套键新旧混合。
func UpdateSuiteDGParams(params map[string]interface{}, idx int, systemdg, datadg, archdg string) {
	if params == nil {
		return
	}
	set := func(key, val string) {
		if strings.TrimSpace(val) == "" {
			return
		}
		if idx <= 0 {
			params[key] = val
		}
		if idx >= 0 {
			suites, _ := params[key+"_suites"].([]string)
			for len(suites) <= idx {
				suites = append(suites, "")
			}
			suites[idx] = val
			params[key+"_suites"] = suites
		}
	}
	set("yac_systemdg", systemdg)
	set("yac_datadg", datadg)
	set("yac_archdg", archdg)
}

// SuiteTargetHosts 过滤 TargetHosts 中属于第 idx 套的子集（无 host_groups 返回全员）。
func SuiteTargetHosts(ctx *runner.StepContext, idx int) []runner.TargetHost {
	all := ctx.HostsToRun()
	if idx < 0 {
		return all
	}
	groups := HostGroupsFromParams(ctx.Params)
	if idx >= len(groups) {
		return all
	}
	want := make(map[string]bool, len(groups[idx]))
	for _, h := range groups[idx] {
		want[h] = true
	}
	out := make([]runner.TargetHost, 0, len(groups[idx]))
	for _, th := range all {
		if want[th.Host] {
			out = append(out, th)
		}
	}
	return out
}
