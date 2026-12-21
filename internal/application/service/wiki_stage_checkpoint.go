package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

// wikiStageCheckpointFlushBatch 限制内存里积压的新缓存行数量。小到让一次长时间
// 引用阶段中途崩溃也不至于丢掉大部分已完成的批次，大到避免"每次调用一次事务"。
const wikiStageCheckpointFlushBatch = 100

// wikiStageCheckpointKey 是内存与落盘共用的复合键：stage 与输入哈希不会包含分隔符。
func wikiStageCheckpointKey(stage, inputHash string) string {
	return stage + "\x00" + inputHash
}

// wikiStageInputHash 把一个阶段调用的"prompt 身份 + 全部输入"内容寻址化。源文本、
// 抽取粒度、自定义指令、语言或候选集合任一变化都会改变哈希，旧缓存行随之失效。
// 参数按键排序序列化，因此 map 迭代顺序不影响结果，两次相同输入必然同哈希。
func wikiStageInputHash(prompt string, params map[string]string) string {
	var sb strings.Builder
	sb.WriteString(prompt)
	sb.WriteByte('\n')
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		sb.WriteString(k)
		sb.WriteByte('\x01')
		sb.WriteString(params[k])
		sb.WriteByte('\n')
	}
	sum := sha256.Sum256([]byte(sb.String()))
	return hex.EncodeToString(sum[:])
}

// wikiStageCheckpoint 是"每文档"的内容寻址缓存句柄（Map 阶段的 Pass 0 段落与引用批次、
// 批级目录规划的每个 chunk）。它永远是纯缓存：调用方命中后只跳过 LLM 调用，身份预留、
// 计划落库与页面写入仍照常执行。nil 接收者代表禁用缓存（Get 恒 miss、Save 空操作），
// 让没有持久领取（Lite/旧路径/单测）的调用方照常工作。
type wikiStageCheckpoint struct {
	claim types.WikiProgressClaim
	repo  interfaces.WikiIngestProgressRepository
	// baseCtx 只用于落盘的派生上下文；数据库写入用干净的超时上下文，避免调用方
	// 取消导致已完成阶段的缓存丢失。
	baseCtx context.Context

	loadOnce sync.Once

	mu    sync.Mutex
	mem   map[string]json.RawMessage
	dirty map[string]types.WikiIngestStageCheckpoint

	flushMu sync.Mutex

	reused atomic.Int64
	saved  atomic.Int64
}

// newWikiStageCheckpoint 在没有持久仓库时返回 nil，使调用方自然退化为无缓存。
func newWikiStageCheckpoint(
	ctx context.Context,
	repo interfaces.WikiIngestProgressRepository,
	claim types.WikiProgressClaim,
) *wikiStageCheckpoint {
	if repo == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return &wikiStageCheckpoint{
		claim:   claim,
		repo:    repo,
		baseCtx: ctx,
		mem:     make(map[string]json.RawMessage),
		dirty:   make(map[string]types.WikiIngestStageCheckpoint),
	}
}

// loadOnceDo 懒加载磁盘上的全部缓存行。读失败只降级为"无缓存"，不阻断 ingest。
func (c *wikiStageCheckpoint) loadOnceDo() {
	c.loadOnce.Do(func() {
		loadCtx, cancel := wikiIngestCleanupContext(c.baseCtx)
		defer cancel()
		rows, err := c.repo.LoadWikiStageCheckpoints(loadCtx, c.claim)
		if err != nil {
			logger.Warnf(c.baseCtx, "wiki ingest: load stage checkpoints failed (continuing uncached): %v", err)
			return
		}
		c.mu.Lock()
		for i := range rows {
			// Payload is stored as a JSON string (see Save); decode back to the
			// original text. A row written by an older binary as raw jsonb is read
			// back verbatim as a fallback.
			var text string
			if err := json.Unmarshal(rows[i].Payload, &text); err != nil {
				text = string(rows[i].Payload)
			}
			c.mem[wikiStageCheckpointKey(rows[i].Stage, rows[i].InputHash)] = json.RawMessage([]byte(text))
		}
		c.mu.Unlock()
	})
}

// Get 返回该 (stage, 输入哈希) 的缓存原始输出；未命中返回 ok=false。
func (c *wikiStageCheckpoint) Get(stage, inputHash string) (json.RawMessage, bool) {
	if c == nil {
		return nil, false
	}
	c.loadOnceDo()
	c.mu.Lock()
	raw, ok := c.mem[wikiStageCheckpointKey(stage, inputHash)]
	c.mu.Unlock()
	if ok {
		c.reused.Add(1)
	}
	return raw, ok
}

// Save 记录一次 LLM 原始输出。payload 可能是任意 LLM 文本（原始 JSON、摘要段落…），
// 未必是合法 JSON，而列在 Postgres 上是 jsonb：因此统一编码成 JSON 字符串存储，
// 读取时再解码。到达批阈值时同步落盘；批次外的落盘交给阶段收尾的 Flush。
func (c *wikiStageCheckpoint) Save(stage, inputHash string, raw []byte) {
	if c == nil || len(raw) == 0 {
		return
	}
	encoded, err := json.Marshal(string(raw))
	if err != nil {
		return
	}
	original := append(json.RawMessage(nil), raw...)
	c.mu.Lock()
	key := wikiStageCheckpointKey(stage, inputHash)
	c.mem[key] = original
	c.dirty[key] = types.WikiIngestStageCheckpoint{
		TenantID: c.claim.TenantID, KnowledgeBaseID: c.claim.KnowledgeBaseID,
		KnowledgeID: c.claim.KnowledgeID, Stage: stage, InputHash: inputHash,
		Payload: json.RawMessage(encoded),
	}
	flush := len(c.dirty) >= wikiStageCheckpointFlushBatch
	c.mu.Unlock()
	if flush {
		c.flush()
	}
}

// Flush 落盘所有待写缓存行；在 Pass 0 / 引用阶段结束时调用。
func (c *wikiStageCheckpoint) Flush() {
	if c == nil {
		return
	}
	c.flush()
}

func (c *wikiStageCheckpoint) flush() {
	c.flushMu.Lock()
	defer c.flushMu.Unlock()

	c.mu.Lock()
	if len(c.dirty) == 0 {
		c.mu.Unlock()
		return
	}
	rows := make([]types.WikiIngestStageCheckpoint, 0, len(c.dirty))
	for _, row := range c.dirty {
		rows = append(rows, row)
	}
	c.dirty = make(map[string]types.WikiIngestStageCheckpoint)
	c.mu.Unlock()

	// 稳定排序让并发落盘对数据库的行顺序一致，减少锁竞争时的跳行。
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Stage != rows[j].Stage {
			return rows[i].Stage < rows[j].Stage
		}
		return rows[i].InputHash < rows[j].InputHash
	})

	flushCtx, cancel := wikiIngestCleanupContext(c.baseCtx)
	defer cancel()
	if err := c.repo.SaveWikiStageCheckpoints(flushCtx, c.claim, rows); err != nil {
		// 失主或瞬时错误都不应影响 ingest：未落盘的行之后会自然重算。
		logger.Warnf(c.baseCtx, "wiki ingest: save stage checkpoints failed (dropping %d cached rows): %v", len(rows), err)
		return
	}
	c.saved.Add(int64(len(rows)))
}

// Stats 返回本句柄累计的缓存命中数与落盘数，供观测日志使用。
func (c *wikiStageCheckpoint) Stats() (reused, saved int64) {
	if c == nil {
		return 0, 0
	}
	return c.reused.Load(), c.saved.Load()
}
