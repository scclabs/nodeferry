// Package state 是 agent 的本地进度账（文件版）。
//
// 它实现 internal/agent.Journal 的三条语义（Record / Pending / Lookup），落盘形态是
// **追加式 JSONL**：一行一条状态变迁，同一个 actionId 可以有多行历史，读的时候取最新那条。
//
// 为什么是追加而不是"一条记录一个文件"或"每次重写整个文件"：
//   - 契约 §3.3 要求"先落盘、后回执"，所以每次 Record 都要真落盘（fsync）。追加一行 + fsync
//     的代价与记录条数无关；而"重写整个文件"会随批次变大越来越慢，还会把不相关的记录也拖进
//     一次崩溃窗口里；
//   - 崩溃只可能损坏**最后一行**（截断），前面每一行都是完整的 JSON。解析时跳过坏行即可，
//     不会因为一行坏了就把整台节点的进度账判死——那等于让一次掉电变成永久失联；
//   - 历史行留着有用：事后排查"这台机器当时到底走到哪一步"靠的就是它。膨胀到阈值时
//     Compact 会把每个 actionId 只留最新一条，并且是原子替换。
//
// 谁写谁读：常驻 agent 是唯一写者；带外 `agent recover` 用 OpenReadOnly 读同一份文件，
// 因此这里不做跨进程锁——但 Record 在只读模式下会明确报错，而不是静默不写。
package state

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/scclabs/nodeferry/internal/contract"
)

const (
	// journalFileName 是进度账的文件名（放在 StateDir 下）。
	journalFileName = "actions.jsonl"
	// compactThreshold 是触发自动整理的历史行数下限：一行一次状态变迁，
	// 几十个动作也就上百行，到 512 行说明积累了不少历史。
	compactThreshold = 512
	// DefaultMinKeepTerminal 是整理进度账时按插入顺序无条件保留的最新终态记录下限。
	// 无论记录距今多久，排在最后的至少这么多条可淘汰终态记录都会保留，
	// 以保证近期批次幂等回放与断连补报不受裁剪影响。
	DefaultMinKeepTerminal = 500
	// DefaultTerminalRetention 是历史终态记录的保留时间窗：
	// 超出保底条数且距今超过该时长的终态记录，会在整理时裁剪。
	DefaultTerminalRetention = 30 * 24 * time.Hour
	// dirMode/fileMode 是目录与文件权限。进度账里有节点路径与动作结果，不是密钥，但也没必要给同机其他用户看。
	dirMode  = 0o700
	fileMode = 0o600
)

// Journal 是一个文件里的本地进度账。
type Journal struct {
	dir      string
	path     string
	readOnly bool

	mu                sync.Mutex
	file              *os.File
	order             []string
	states            map[string]contract.ActionState
	now               func() time.Time
	minKeepTerminal   int
	terminalRetention time.Duration
	// lines 是当前文件里的行数（含历史行），用于判断要不要整理。
	lines int
	// corrupt 是被跳过的坏行数（截断的最后一行也算）。
	corrupt int
	// torn 表示读取时文件尾部没有结尾换行（上次写到一半就退出了）。
	torn bool
}

// Open 打开（必要时创建）进度账目录，并把已有记录读进内存。
//
// 读进内存不是缓存优化，而是**语义需要**：Pending/Lookup 必须能看到进程上次退出前落下的记录，
// 且必须按插入顺序返回（上报顺序不该随 map 迭代抖动）。
func Open(dir string) (*Journal, error) {
	return open(dir, false)
}

// OpenReadOnly 以只读方式打开：带外 `agent recover` 用它看进度，不会写入、也不会创建目录。
func OpenReadOnly(dir string) (*Journal, error) {
	return open(dir, true)
}

func open(dir string, readOnly bool) (*Journal, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, fmt.Errorf("progress ledger directory is empty: StateDir must be set (stateDir in the agent role config)")
	}
	j := &Journal{
		dir:               dir,
		path:              filepath.Join(dir, journalFileName),
		readOnly:          readOnly,
		states:            map[string]contract.ActionState{},
		now:               time.Now,
		minKeepTerminal:   DefaultMinKeepTerminal,
		terminalRetention: DefaultTerminalRetention,
	}

	if err := j.load(); err != nil {
		return nil, err
	}

	if !readOnly {
		if err := os.MkdirAll(dir, dirMode); err != nil {
			return nil, fmt.Errorf("create progress ledger directory %s: %w", dir, err)
		}
		// 首次创建文件时同步目录项，否则"文件建了但目录项没落盘"会让记录在掉电后消失。
		if _, err := os.Stat(j.path); os.IsNotExist(err) {
			f, err := os.OpenFile(j.path, os.O_CREATE|os.O_WRONLY, fileMode)
			if err != nil {
				return nil, fmt.Errorf("create progress ledger %s: %w", j.path, err)
			}
			_ = f.Close()
			syncDir(dir)
		}
		f, err := os.OpenFile(j.path, os.O_APPEND|os.O_WRONLY, fileMode)
		if err != nil {
			return nil, fmt.Errorf("open progress ledger %s: %w", j.path, err)
		}
		if j.torn {
			// 尾部半行没有换行：先补一个换行，让它独立成一条坏行（仍计入 Corrupt）。
			// 否则下一条记录会接在半行后面，整行一起被判坏，已回执的记录重开后丢失。
			if _, err := f.Write([]byte{'\n'}); err != nil {
				_ = f.Close()
				return nil, fmt.Errorf("terminate torn line in progress ledger %s: %w", j.path, err)
			}
			if err := f.Sync(); err != nil {
				_ = f.Close()
				return nil, fmt.Errorf("sync progress ledger %s: %w", j.path, err)
			}
		}
		j.file = f
		if j.lines > compactThreshold && j.lines > 2*len(j.states) {
			// 整理失败不该让 agent 起不来：历史行多一点只影响文件大小，不影响正确性。
			// compactLocked 自己负责把写句柄恢复回去；万一是它恢复不了，Record 会明确报错。
			_ = j.compactLocked()
		}
	}
	return j, nil
}

// load 读取已有记录；文件不存在是正常状态（新节点第一次跑）。
func (j *Journal) load() error {
	data, err := os.ReadFile(j.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read progress ledger %s: %w", j.path, err)
	}
	j.torn = len(data) > 0 && data[len(data)-1] != '\n'
	for _, raw := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		j.lines++
		var st contract.ActionState
		if err := json.Unmarshal(raw, &st); err != nil {
			// 坏行一律跳过：最后一行很可能是崩溃时的半行写入，中间行损坏也不该让整本账作废。
			j.corrupt++
			continue
		}
		if st.ActionID == "" {
			j.corrupt++
			continue
		}
		j.mergeLocked(st)
	}
	return nil
}

// mergeLocked 把一条记录并进内存索引（同一 actionId 只留最新，更旧的时间戳不覆盖）。
func (j *Journal) mergeLocked(st contract.ActionState) {
	if prev, ok := j.states[st.ActionID]; ok {
		if prev.UpdatedAtUnix > st.UpdatedAtUnix {
			// 迟到的旧记录不许把新结果盖回去：这在"定时落盘"与"动作收尾"并发时真会发生。
			return
		}
	} else {
		j.order = append(j.order, st.ActionID)
	}
	j.states[st.ActionID] = cloneState(st)
}

// Record 追加一条进度并落盘。返回 nil 表示**这一条已经持久**（fsync 过），回执才可以发出去。
func (j *Journal) Record(_ context.Context, st contract.ActionState) error {
	if st.ActionID == "" {
		// 没有幂等键的记录既不能被上报（hub 对不上号），也不能被幂等回放。
		return fmt.Errorf("action progress is missing actionId: it is both the idempotency key and the report dedup key, so it cannot be recorded")
	}
	if !st.State.Valid() {
		return fmt.Errorf("action progress %s has state %q, which is not one of pending/running/succeeded/failed/unknown", st.ActionID, st.State)
	}
	if j.readOnly {
		return fmt.Errorf("progress ledger was opened read-only; cannot record %s/%s", st.ActionID, st.State)
	}

	j.mu.Lock()
	defer j.mu.Unlock()

	if j.file == nil {
		// 走到这里说明写句柄在整理过程中丢了。宁可明确报错（外层表现为动作失败），
		// 也不能让"以为记账了"变成现实——那会直接破坏契约 §3.3 的"先落盘、后回执"。
		return fmt.Errorf("write handle for progress ledger %s is unavailable (the last compaction may have failed)", j.path)
	}

	// 更旧的记录直接当无操作：连磁盘都不必写，它本来就会被读的时候过滤掉。
	if prev, ok := j.states[st.ActionID]; ok && prev.UpdatedAtUnix > st.UpdatedAtUnix {
		return nil
	}

	line, err := json.Marshal(st)
	if err != nil {
		return fmt.Errorf("encode progress %s: %w", st.ActionID, err)
	}
	line = append(line, '\n')

	if _, err := j.file.Write(line); err != nil {
		return fmt.Errorf("write progress ledger %s: %w", j.path, err)
	}
	if err := j.file.Sync(); err != nil {
		// 写成功但同步失败：这条的持久性是未知的，因此**不更新内存索引**，让调用方看到一个错误
		// 而不是"以为已经落盘"。下次 Open 读文件时会看到它，届时才算数。
		return fmt.Errorf("sync progress ledger %s: %w", j.path, err)
	}

	j.lines++
	j.mergeLocked(st)
	return nil
}

// Pending 返回还没到终态的记录（重连后补报用），按插入顺序。
//
// 终态不在这里返回：已经结束的动作靠 Lookup 幂等回放给重复下发，而不是当成"还没做完"重复上报。
func (j *Journal) Pending(_ context.Context) ([]contract.ActionState, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := make([]contract.ActionState, 0, len(j.order))
	for _, id := range j.order {
		st := j.states[id]
		if st.State.Terminal() {
			continue
		}
		out = append(out, cloneState(st))
	}
	return out, nil
}

// ToReport 返回断连补报要上报的记录（选择规则见 contract.SelectReportable）。
// 它与 Pending 并存：Pending 的语义不变，补报改用这里。
func (j *Journal) ToReport(_ context.Context) ([]contract.ActionState, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	all := make([]contract.ActionState, 0, len(j.order))
	for _, id := range j.order {
		all = append(all, j.states[id])
	}
	return contract.SelectReportable(all, contract.ReportCutoverCap), nil
}

// Lookup 按 actionId 查最新记录。
func (j *Journal) Lookup(_ context.Context, actionID string) (contract.ActionState, bool, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	st, ok := j.states[actionID]
	if !ok {
		return contract.ActionState{}, false, nil
	}
	return cloneState(st), true, nil
}

// Len 返回账上不同 actionId 的条数（观测用）。
func (j *Journal) Len() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return len(j.states)
}

// Corrupt 返回读取时被跳过的坏行数。它不为 0 通常意味着上次是异常退出，
// 值得在 agent 日志里露面——那是"这台机器上发生过掉电/被杀"的现场证据。
func (j *Journal) Corrupt() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.corrupt
}

// Path 返回进度账文件路径。
func (j *Journal) Path() string { return j.path }

// Close 关闭写句柄。只读打开时是空操作。
func (j *Journal) Close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.file == nil {
		return nil
	}
	err := j.file.Close()
	j.file = nil
	return err
}

// Compact 把每个 actionId 只留最新一条、裁剪超期历史终态记录，并原子替换原文件。
//
// 保留历史的代价是文件随状态变迁线性增长；整理后用 rename 一次性换掉，
// 读到的要么是完整旧账、要么是完整新账，不存在"整理到一半"的中间态。
// 裁剪策略严格保守：只淘汰同时满足"已终结（succeeded/failed）+ 不在最新 minKeepTerminal
// 条可淘汰终态记录内 + 具备有效时间戳且早于 now - terminalRetention"的历史记录；
// pending / running / unknown 以及无有效时间戳的记录永不淘汰。
func (j *Journal) Compact(_ context.Context) error {
	if j.readOnly {
		return fmt.Errorf("progress ledger was opened read-only; cannot compact")
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.compactLocked()
}

// canPruneState 报告该状态是否允许在整理时按保留策略淘汰。
//
// contract.State.Terminal() 包含 succeeded、failed 和 unknown；
// 其中 unknown 表示动作已越过不可逆点但结果未知、待 hub 对账，删掉它会让后续重放失去
// "禁止重做"的本地防线，因此只淘汰已有明确终局的 succeeded 与 failed，
// pending / running / unknown 一律永久保留。
func canPruneState(s contract.State) bool {
	return s == contract.StateSucceeded || s == contract.StateFailed
}

// planCompactLocked 计算本次整理后应保留的顺序与被淘汰的 actionId 列表，
// 期间不改动内存状态，供磁盘原子替换成功后再一次性提交。
func (j *Journal) planCompactLocked() (keptOrder, prunedIDs []string) {
	nowFn := j.now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := time.Unix(nowFn().Unix(), 0)
	minKeep := j.minKeepTerminal
	if minKeep < 0 {
		minKeep = 0
	}

	keep := make([]bool, len(j.order))
	terminalSeen := 0
	for i := len(j.order) - 1; i >= 0; i-- {
		st := j.states[j.order[i]]
		if !canPruneState(st.State) {
			keep[i] = true
			continue
		}
		terminalSeen++
		if terminalSeen <= minKeep {
			keep[i] = true
			continue
		}
		if st.UpdatedAtUnix <= 0 {
			keep[i] = true
			continue
		}
		updatedAt := time.Unix(int64(st.UpdatedAtUnix), 0)
		if now.Sub(updatedAt) <= j.terminalRetention {
			keep[i] = true
			continue
		}
	}

	keptOrder = make([]string, 0, len(j.order))
	for i, id := range j.order {
		if keep[i] {
			keptOrder = append(keptOrder, id)
		} else {
			prunedIDs = append(prunedIDs, id)
		}
	}
	return keptOrder, prunedIDs
}

func (j *Journal) compactLocked() error {
	keptOrder, prunedIDs := j.planCompactLocked()

	tmp, err := os.CreateTemp(j.dir, ".actions-compact-*")
	if err != nil {
		return fmt.Errorf("create compaction temp file in %s: %w", j.dir, err)
	}
	tmpName := tmp.Name()
	defer func() {
		if _, statErr := os.Stat(tmpName); statErr == nil {
			_ = os.Remove(tmpName)
		}
	}()

	lines := 0
	for _, id := range keptOrder {
		line, err := json.Marshal(j.states[id])
		if err != nil {
			tmp.Close()
			return fmt.Errorf("encode progress %s: %w", id, err)
		}
		if _, err := tmp.Write(append(line, '\n')); err != nil {
			tmp.Close()
			return fmt.Errorf("write compacted result: %w", err)
		}
		lines++
	}
	if err := tmp.Chmod(fileMode); err != nil {
		tmp.Close()
		return fmt.Errorf("set permissions on compacted result: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("sync compacted result: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close compacted result: %w", err)
	}

	// 先关旧句柄再改名，避免继续往已被替换的文件里追加。
	if j.file != nil {
		if err := j.file.Close(); err != nil {
			return fmt.Errorf("close old progress ledger before compaction: %w", err)
		}
		j.file = nil
	}
	if err := os.Rename(tmpName, j.path); err != nil {
		// 改名失败时原文件还在，但句柄已经被关掉了：立刻重新打开，否则后续 Record 全部失败。
		if f, reopenErr := os.OpenFile(j.path, os.O_APPEND|os.O_WRONLY, fileMode); reopenErr == nil {
			j.file = f
		}
		return fmt.Errorf("replace progress ledger %s: %w", j.path, err)
	}
	syncDir(j.dir)

	// 磁盘文件已原子替换为裁剪后的新账本：立即提交内存索引变更，
	// 保证在替换失败前绝不丢内存数据、替换成功后内存与磁盘严格一致。
	j.order = keptOrder
	for _, id := range prunedIDs {
		delete(j.states, id)
	}
	j.lines = lines

	f, err := os.OpenFile(j.path, os.O_APPEND|os.O_WRONLY, fileMode)
	if err != nil {
		return fmt.Errorf("reopen progress ledger %s: %w", j.path, err)
	}
	j.file = f
	return nil
}

// cloneState 返回记录副本：Result 是 []byte，直接交出去之后调用方一改，
// 账本里"当时落地的结果"就跟着变了，而所有上报与断言都建立在那份内容之上。
func cloneState(st contract.ActionState) contract.ActionState {
	if st.Result != nil {
		st.Result = append([]byte(nil), st.Result...)
	}
	return st
}

// syncDir 同步目录项（尽力而为：多数文件系统上它只影响"刚创建的文件是否会随掉电消失"）。
func syncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}
