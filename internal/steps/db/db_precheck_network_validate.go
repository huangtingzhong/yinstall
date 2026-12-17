package db

import (
	"fmt"
	"net"
	"strings"
	"time"

	commonos "github.com/yinstall/internal/common/os"
	"github.com/yinstall/internal/logging"
	ossteps "github.com/yinstall/internal/steps/os"
)

// netResultAdapter 将 ExecResultForC001 适配为 commonos.NetExecResult
type netResultAdapter struct{ r ExecResultForC001 }

func (a *netResultAdapter) GetExitCode() int {
	if a.r == nil {
		return -1
	}
	return a.r.GetExitCode()
}

func (a *netResultAdapter) GetStdout() string {
	if a.r == nil {
		return ""
	}
	return a.r.GetStdout()
}

// netExecutorAdapter 将 ExecutorForC001 适配为 commonos.NetExecutor
type netExecutorAdapter struct {
	e    ExecutorForC001
	host string
}

func (a *netExecutorAdapter) Execute(cmd string, sudo bool) (commonos.NetExecResult, error) {
	r, err := a.e.Execute(cmd, sudo)
	if err != nil || r == nil {
		return nil, err
	}
	return &netResultAdapter{r: r}, nil
}

func (a *netExecutorAdapter) Host() string {
	return a.host
}

func newNetAdapter(h HostExec) *netExecutorAdapter {
	return &netExecutorAdapter{e: h.Executor, host: h.Host}
}

// RunNetworkValidation 校验并/或自动探测 yac_public_network 与 yac_inter_cidr。
// 将最终结果写回 params；校验失败则返回 error。
// 多套 HA：按套校验/探测（套 k 网段只在套 k 主机上校验；结果写回 _suites 与主套全局键）。
func RunNetworkValidation(hosts []HostExec, params map[string]interface{}, logger *logging.Logger) error {
	if len(hosts) == 0 {
		return fmt.Errorf("no hosts for network validation")
	}

	firstHost := hosts[0].Host
	logger.ConsoleWithType(FirstStepID(), "Network CIDR Validation", firstHost, "start", "", "", 0)
	logger.Info("Running network CIDR validation and auto-detection...")

	if groups := ossteps.SuiteHostsFromParams(params, c001HostNames(hosts)); len(groups) > 1 {
		return runNetworkValidationPerSuite(hosts, params, groups, logger)
	}

	publicNetwork := getParamString(params, "yac_public_network", "")
	interCIDR := getParamString(params, "yac_inter_cidr", "")

	// === Phase 1: public-network ===
	detectedPublic, publicIface, err := detectOrValidatePublicNetwork(hosts, publicNetwork, logger)
	if err != nil {
		return fmt.Errorf("public-network validation failed: %w", err)
	}
	params["yac_public_network"] = detectedPublic
	logger.Info("Public network: %s (interface %s)", detectedPublic, publicIface)

	// === Phase 2: inter-cidr ===
	detectedInter, err := detectOrValidateInterCIDR(hosts, interCIDR, detectedPublic, logger)
	if err != nil {
		return fmt.Errorf("inter-cidr validation failed: %w", err)
	}
	params["yac_inter_cidr"] = detectedInter
	logger.Info("Inter-connect CIDR: %s", detectedInter)

	logger.ConsoleWithType(FirstStepID(), "Network CIDR Validation", firstHost, "success", "",
		fmt.Sprintf("public=%s inter=%s", detectedPublic, detectedInter), time.Duration(0))
	return nil
}

// runNetworkValidationPerSuite 多套 HA 网段校验：每套用本套 public/inter 值（缺省从套内主机自动探测）。
func runNetworkValidationPerSuite(hosts []HostExec, params map[string]interface{}, groups [][]string, logger *logging.Logger) error {
	n := len(groups)
	pubSuites := stringSuitesOrPrimary(params, "yac_public_network", n)
	interSuites := stringSuitesOrPrimary(params, "yac_inter_cidr", n)
	detectedPub := make([]string, n)
	detectedInter := make([]string, n)
	for k, g := range groups {
		suiteHosts := c001HostsInSet(hosts, g)
		if len(suiteHosts) == 0 {
			continue
		}
		pub := ""
		if pubSuites != nil {
			pub = pubSuites[k]
		}
		inter := ""
		if interSuites != nil {
			inter = interSuites[k]
		}
		dp, iface, err := detectOrValidatePublicNetwork(suiteHosts, pub, logger)
		if err != nil {
			return fmt.Errorf("suite %d: public-network validation failed: %w", k+1, err)
		}
		di, err := detectOrValidateInterCIDR(suiteHosts, inter, dp, logger)
		if err != nil {
			return fmt.Errorf("suite %d: inter-cidr validation failed: %w", k+1, err)
		}
		detectedPub[k], detectedInter[k] = dp, di
		logger.Info("Suite %d/%d: public=%s (iface %s) inter=%s", k+1, n, dp, iface, di)
	}
	params["yac_public_network_suites"] = detectedPub
	params["yac_public_network"] = detectedPub[0]
	params["yac_inter_cidr_suites"] = detectedInter
	params["yac_inter_cidr"] = detectedInter[0]
	logger.ConsoleWithType(FirstStepID(), "Network CIDR Validation", hosts[0].Host, "success", "",
		fmt.Sprintf("suites=%d public[0]=%s inter[0]=%s", n, detectedPub[0], detectedInter[0]), time.Duration(0))
	return nil
}

// ValidateDBReplicaCIDR 校验 --db-replica-cidr：空则跳过；非空则各节点须存在该网段网卡。
// 多套 HA：按套校验（套 k 的 replica 网段在套 k 主机上）。
func ValidateDBReplicaCIDR(hosts []HostExec, params map[string]interface{}, logger *logging.Logger) error {
	if groups := ossteps.SuiteHostsFromParams(params, c001HostNames(hosts)); len(groups) > 1 {
		rs := stringSuitesOrPrimary(params, "db_replica_cidr", len(groups))
		for k, g := range groups {
			rc := ""
			if rs != nil {
				rc = strings.TrimSpace(rs[k])
			}
			if rc == "" {
				continue
			}
			suiteHosts := c001HostsInSet(hosts, g)
			if len(suiteHosts) == 0 {
				continue
			}
			if logger != nil {
				logger.Info("Validating db_replica_cidr=%s on %d host(s) of suite %d...", rc, len(suiteHosts), k+1)
			}
			if _, err := validateHostCIDR(suiteHosts, rc, fmt.Sprintf("db-replica-cidr (suite %d)", k+1), logger); err != nil {
				return fmt.Errorf("db-replica-cidr validation failed: %w", err)
			}
		}
		return nil
	}
	replicaCIDR := strings.TrimSpace(getParamString(params, "db_replica_cidr", ""))
	if replicaCIDR == "" {
		return nil
	}
	if logger != nil {
		logger.Info("Validating db_replica_cidr=%s on %d host(s)...", replicaCIDR, len(hosts))
	}
	if _, err := validateHostCIDR(hosts, replicaCIDR, "db-replica-cidr", logger); err != nil {
		return fmt.Errorf("db-replica-cidr validation failed: %w", err)
	}
	if logger != nil {
		logger.Info("db_replica_cidr validated: %s", replicaCIDR)
	}
	return nil
}

// detectOrValidatePublicNetwork 处理 public-network：为空则自动探测，非空则校验。
// 返回 CIDR 字符串与网卡名。
func detectOrValidatePublicNetwork(hosts []HostExec, publicNetwork string, logger *logging.Logger) (string, string, error) {
	if publicNetwork == "" {
		return autoDetectPublicNetwork(hosts, logger)
	}
	return validatePublicNetwork(hosts, publicNetwork, logger)
}

// autoDetectPublicNetwork 自动探测包含各节点业务 IP 的 public CIDR。
func autoDetectPublicNetwork(hosts []HostExec, logger *logging.Logger) (string, string, error) {
	firstAdapter := newNetAdapter(hosts[0])
	info, err := commonos.GetInterfaceForIP(firstAdapter, hosts[0].Host)
	if err != nil {
		return "", "", fmt.Errorf("cannot find interface for public IP %s on first node: %w", hosts[0].Host, err)
	}

	logger.Info("Auto-detected public network: %s (from interface %s on %s)", info.CIDR, info.Name, hosts[0].Host)

	for i := 1; i < len(hosts); i++ {
		inSubnet, err := commonos.IPInSubnet(hosts[i].Host, info.CIDR)
		if err != nil {
			return "", "", fmt.Errorf("failed to check node %s against CIDR %s: %w", hosts[i].Host, info.CIDR, err)
		}
		if !inSubnet {
			return "", "", fmt.Errorf("node %s (IP %s) is not in auto-detected public network %s", hosts[i].Host, hosts[i].Host, info.CIDR)
		}
	}

	return info.CIDR, info.Name, nil
}

// validatePublicNetwork 校验用户提供的 public-network CIDR 是否包含所有节点 IP。
func validatePublicNetwork(hosts []HostExec, publicNetwork string, logger *logging.Logger) (string, string, error) {
	_, _, err := net.ParseCIDR(publicNetwork)
	if err != nil {
		return "", "", fmt.Errorf("invalid public-network CIDR format %q: %w", publicNetwork, err)
	}

	firstAdapter := newNetAdapter(hosts[0])
	info, err := commonos.GetInterfaceForIP(firstAdapter, hosts[0].Host)
	if err != nil {
		return "", "", fmt.Errorf("cannot find interface for public IP %s on first node: %w", hosts[0].Host, err)
	}

	actualCIDR := info.CIDR
	if !sameCIDR(actualCIDR, publicNetwork) {
		return "", "", fmt.Errorf("provided public-network %s does not match actual public CIDR %s on node %s",
			publicNetwork, actualCIDR, hosts[0].Host)
	}

	for i := 1; i < len(hosts); i++ {
		inSubnet, err := commonos.IPInSubnet(hosts[i].Host, publicNetwork)
		if err != nil {
			return "", "", fmt.Errorf("failed to check node %s against CIDR %s: %w", hosts[i].Host, publicNetwork, err)
		}
		if !inSubnet {
			return "", "", fmt.Errorf("node %s (IP %s) is not in provided public network %s", hosts[i].Host, hosts[i].Host, publicNetwork)
		}
	}

	logger.Info("Public network %s validated: all nodes in subnet, interface %s", publicNetwork, info.Name)
	return publicNetwork, info.Name, nil
}

// detectOrValidateInterCIDR 处理 inter-cidr：为空则自动探测，非空则校验。
func detectOrValidateInterCIDR(hosts []HostExec, interCIDR, publicNetwork string, logger *logging.Logger) (string, error) {
	if interCIDR == "" {
		return autoDetectInterCIDR(hosts, publicNetwork, logger)
	}
	return validateInterCIDR(hosts, interCIDR, logger)
}

// autoDetectInterCIDR 在所有节点上寻找一致的“非 public”互联网段。
// 若找不到则回退为 publicNetwork。
func autoDetectInterCIDR(hosts []HostExec, publicNetwork string, logger *logging.Logger) (string, error) {
	type ifaceKey struct {
		CIDR string
		Name string
	}

	// 收集每个节点上的网卡信息
	nodeIfaces := make([][]commonos.InterfaceInfo, len(hosts))
	for i, h := range hosts {
		adapter := newNetAdapter(h)
		ifaces, err := commonos.GetHostInterfaces(adapter, h.Host)
		if err != nil {
			logger.Warn("Failed to get interfaces on node %s: %v", h.Host, err)
			nodeIfaces[i] = nil
			continue
		}
		nodeIfaces[i] = ifaces
	}

	// 构建候选：(CIDR, 网卡名) -> 出现在多少个节点
	candidateCounts := make(map[ifaceKey]int)
	for _, ifaces := range nodeIfaces {
		if ifaces == nil {
			continue
		}
		seen := make(map[ifaceKey]bool)
		for _, info := range ifaces {
			key := ifaceKey{CIDR: info.CIDR, Name: info.Name}
			if !seen[key] {
				seen[key] = true
				candidateCounts[key]++
			}
		}
	}

	// 选择在所有节点都存在且 CIDR+网卡名一致的候选
	nodeCount := len(hosts)
	var bestCandidate ifaceKey
	found := false
	for key, count := range candidateCounts {
		if count == nodeCount {
			if !found {
				bestCandidate = key
				found = true
			} else if key.CIDR < bestCandidate.CIDR {
				bestCandidate = key
			}
		}
	}

	if found {
		logger.Info("Auto-detected inter-connect network: %s (interface %s, consistent on all %d nodes)",
			bestCandidate.CIDR, bestCandidate.Name, nodeCount)
		return bestCandidate.CIDR, nil
	}

	logger.Warn("No dedicated inter-connect network found, using public network %s", publicNetwork)
	return publicNetwork, nil
}

// validateInterCIDR 校验用户提供的 inter-cidr 在各节点均存在，且网卡名一致。
func validateInterCIDR(hosts []HostExec, interCIDR string, logger *logging.Logger) (string, error) {
	return validateHostCIDR(hosts, interCIDR, "inter-cidr", logger)
}

// ValidateHostCIDR 校验 CIDR 在各节点均存在且网卡名一致（导出供 standby CE 等复用）。
func ValidateHostCIDR(hosts []HostExec, cidr, label string, logger *logging.Logger) (string, error) {
	return validateHostCIDR(hosts, cidr, label, logger)
}

// ValidateYACNetworksOnHosts 在目标节点上校验 inter-cidr（必填）与可选 public-network 网卡存在且网卡名一致。
// 不做空 CIDR 自动探测（standby CE 要求显式 --yac-inter-cidr）。
func ValidateYACNetworksOnHosts(hosts []HostExec, interCIDR, publicNetwork string, logger *logging.Logger) error {
	if len(hosts) == 0 {
		return fmt.Errorf("no hosts for YAC network validation")
	}
	interCIDR = strings.TrimSpace(interCIDR)
	if interCIDR == "" {
		return fmt.Errorf("--yac-inter-cidr is required")
	}
	if _, err := validateHostCIDR(hosts, interCIDR, "inter-cidr", logger); err != nil {
		return err
	}
	publicNetwork = strings.TrimSpace(publicNetwork)
	if publicNetwork == "" {
		if logger != nil {
			logger.Info("yac_public_network empty: skip public-network interface check on targets")
		}
		return nil
	}
	if _, err := validateHostCIDR(hosts, publicNetwork, "public-network", logger); err != nil {
		return err
	}
	return nil
}

// validateHostCIDR 校验 CIDR 在各节点均存在且网卡名一致；label 用于日志/错误文案（如 inter-cidr、db-replica-cidr）。
func validateHostCIDR(hosts []HostExec, cidr, label string, logger *logging.Logger) (string, error) {
	_, _, err := net.ParseCIDR(cidr)
	if err != nil {
		return "", fmt.Errorf("invalid %s CIDR format %q: %w", label, cidr, err)
	}

	var ifaceNames []string
	for _, h := range hosts {
		adapter := newNetAdapter(h)
		ifaces, err := commonos.GetHostInterfaces(adapter, "")
		if err != nil {
			return "", fmt.Errorf("failed to get interfaces on node %s: %w", h.Host, err)
		}

		var matchedIface string
		for _, info := range ifaces {
			if sameCIDR(info.CIDR, cidr) {
				matchedIface = info.Name
				break
			}
		}
		if matchedIface == "" {
			return "", fmt.Errorf("%s %s not found on node %s (no interface matches this subnet)", label, cidr, h.Host)
		}
		ifaceNames = append(ifaceNames, matchedIface)
		if logger != nil {
			logger.Info("Node %s: %s %s matched interface %s", h.Host, label, cidr, matchedIface)
		}
	}

	refIface := ifaceNames[0]
	for i := 1; i < len(ifaceNames); i++ {
		if ifaceNames[i] != refIface {
			var details []string
			for j, h := range hosts {
				details = append(details, fmt.Sprintf("node %s uses %s", h.Host, ifaceNames[j]))
			}
			return "", fmt.Errorf("%s %s interface mismatch: %s", label, cidr, strings.Join(details, ", "))
		}
	}

	if logger != nil {
		logger.Info("%s %s validated: interface %s on all %d nodes", label, cidr, refIface, len(hosts))
	}
	return cidr, nil
}

// sameCIDR 判断两个 CIDR 字符串是否表示同一网段
func sameCIDR(a, b string) bool {
	_, netA, errA := net.ParseCIDR(a)
	_, netB, errB := net.ParseCIDR(b)
	if errA != nil || errB != nil {
		return a == b
	}
	return netA.String() == netB.String()
}
