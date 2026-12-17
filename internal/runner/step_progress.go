package runner

// StepProgress 维护安装进度：序号只给实际执行的步骤（跳过的 Optional 不占号）；
// Total 为冻结分母（BUG-09：入口按最终列表全长一次算定，运行期不变）。
type StepProgress struct {
	total int
	next  int
}

// NewStepProgress 创建进度计数器；plannedTotal 为最终步骤列表全长（BUG-09 冻结分母，运行期不变）。
func NewStepProgress(plannedTotal int) *StepProgress {
	if plannedTotal < 0 {
		plannedTotal = 0
	}
	return &StepProgress{total: plannedTotal}
}

// Total 返回冻结分母（BUG-09：运行期不变）。
func (p *StepProgress) Total() int {
	if p == nil {
		return 0
	}
	return p.total
}

// Next 返回下一条将分配的序号（已分配步数），用于挂钩 collect 的起始 offset。
func (p *StepProgress) Next() int {
	if p == nil {
		return 0
	}
	return p.next
}

// assignProgress 为即将执行的步骤分配 (index, total)。
func (p *StepProgress) assignProgress() (index, total int) {
	if p == nil {
		return 0, 0
	}
	index = p.next
	total = p.total
	p.next++
	return index, total
}

// includeOptionalRunning 在 Optional 步骤确定执行（PreCheck 通过）时分配序号。
// BUG-09：不再动态扩大 Total——分母由入口按最终步骤列表全长冻结，全程稳定；
// 被跳过的 Optional 不占序号（索引稀疏但恒 <= Total）。
func (p *StepProgress) includeOptionalRunning() (index, total int) {
	if p == nil {
		return 0, 0
	}
	return p.assignProgress()
}

// CountNonOptionalSteps 统计步骤列表中非 Optional 的条目数（用于进度分母初值）。
func CountNonOptionalSteps(steps []*Step) int {
	n := 0
	for _, s := range steps {
		if s != nil && !s.Optional {
			n++
		}
	}
	return n
}

// CountCollectProgressSteps 统计 collect 管线进度分母（BUG-09：全长基线，含 Optional；
// skipConnectivity 为 true 时不计 R-001——安装挂钩复用连接）。
func CountCollectProgressSteps(steps []*Step, skipConnectivity bool) int {
	n := 0
	for _, s := range steps {
		if s == nil {
			continue
		}
		if skipConnectivity && s.ID == "R-001" {
			continue
		}
		n++
	}
	return n
}
