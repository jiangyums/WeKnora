package service

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/models/api"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/redis/go-redis/v9"
)

// poolKeyPrefix 是 key pool 的 Redis key 前缀（按模型隔离）。
const poolKeyPrefix = "weknora:keypool"

func poolKey(modelID string) string { return poolKeyPrefix + ":" + modelID }

// acquireScript 原子挑选一个可用 key：跳过处于退避中（bk hash）和 1.5s 冷却中的 key，
// 选中即写 last_used。返回 {1, idx} 或 {0, ""}。
//
// KEYS[1] = pool hash（idx → last_used_ms）
// KEYS[2] = backoff hash（idx → 退避截止 ms）
// ARGV[1] = now, ARGV[2] = min_gap (1500ms)
var acquireScript = redis.NewScript(`
	local pool_key = KEYS[1]
	local bk_key = KEYS[2]
	local now = tonumber(ARGV[1])
	local min_gap = tonumber(ARGV[2])

	local function key_available(idx, last)
		-- 处于退避中的 key 直接跳过
		local bk_until = redis.call('HGET', bk_key, idx)
		if bk_until and tonumber(bk_until) > now then
			return false
		end
		return (now - (tonumber(last) or 0)) >= min_gap
	end

	local h = redis.call("HGETALL", pool_key)
	if not h or #h == 0 then
		return {0, ""}
	end

	for i = 1, #h, 2 do
		local idx = h[i]
		if key_available(idx, h[i+1]) then
			redis.call("HSET", pool_key, idx, now)
			return {1, idx}
		end
	end

	return {0, ""}
`)

// tripKeyScript per-key 退避：命中 4xx/5xx 的那个 key 单独进入退避（指数：1m→2m→4m→…→2h cap），
// 其他 key 不受影响。strikes 按 key 计数。
//
// KEYS[1] = backoff hash, KEYS[2] = strikes hash
// ARGV[1] = idx, ARGV[2] = now
var tripKeyScript = redis.NewScript(`
	local bk = KEYS[1]
	local bks = KEYS[2]
	local idx = ARGV[1]
	local now = tonumber(ARGV[2])

	local strikes = redis.call('HINCRBY', bks, idx, 1)
	-- 1m, 2m, 4m, ... 封顶 2h
	local backoff = 60000
	local i = 1
	while i < strikes and backoff < 7200000 do
		backoff = backoff * 2
		i = i + 1
	end
	redis.call('HSET', bk, idx, now + backoff)
	return backoff
`)

// acquireKeyFromPool 从 key pool 为 modelID 挑选一个可用的 key ID。
// 跳过退避中 / 1.5s 冷却中的 key；全不可用时返回空串（调用方阻塞重试或回退单 key）。
func acquireKeyFromPool(ctx context.Context, rdb *redis.Client, modelID string) (string, error) {
	now := time.Now().UnixMilli()
	res := acquireScript.Run(ctx, rdb, []string{poolKey(modelID), poolKey(modelID) + ":bk"}, now, 1500)
	if res.Err() != nil {
		return "", fmt.Errorf("redis acquire key error: %w", res.Err())
	}
	raw, err := res.Result()
	if err != nil {
		return "", fmt.Errorf("redis acquire key result error: %w", err)
	}
	arr, ok := raw.([]interface{})
	if !ok || len(arr) < 2 {
		return "", fmt.Errorf("unexpected acquire key result")
	}
	status, ok1 := luaNumber(arr[0])
	idx, ok2 := arr[1].(string)
	if !ok1 || !ok2 {
		return "", fmt.Errorf("unexpected acquire key result types")
	}
	if status != 1 {
		return "", nil // 全在冷却/退避中，调用方可重试
	}
	return fmt.Sprintf("%s:%s", poolKey(modelID), idx), nil
}

// tripKey 让 idx 这个 key 进入指数退避（per-key，不影响其他 key）。
func tripKey(ctx context.Context, rdb *redis.Client, modelID, idx string) {
	_ = tripKeyScript.Run(ctx, rdb,
		[]string{poolKey(modelID) + ":bk", poolKey(modelID) + ":bks"},
		idx, time.Now().UnixMilli()).Err()
}

// ensurePoolScript 为缺失的 idx 补初始值 0，已存在的 idx 不动（HSETNX 幂等）。
var ensurePoolScript = redis.NewScript(`
	local pool_key = KEYS[1]
	local count = tonumber(ARGV[1])
	for i = 0, count - 1 do
		redis.call('HSETNX', pool_key, i, '0')
	end
	return count
`)

// EnsureKeyPoolInitialized 确保 pool hash 覆盖 idx 0..keyCount-1（只补缺失的，
// 不覆盖已有冷却时间戳）。注意：不能用 pipeline HSet —— 覆盖语义会清零冷却。
func EnsureKeyPoolInitialized(ctx context.Context, rdb *redis.Client, modelID string, keyCount int) error {
	if keyCount <= 0 {
		return nil
	}
	if err := ensurePoolScript.Run(ctx, rdb, []string{poolKey(modelID)}, keyCount).Err(); err != nil {
		return fmt.Errorf("redis init pool error: %w", err)
	}
	return nil
}

// acquireKeyWithWait 阻塞等待一个可用的 key（最多 2s，每 200ms 重试）。
// 超时/出错返回空串，调用方回退单 key。
func acquireKeyWithWait(ctx context.Context, rdb *redis.Client, modelID string) string {
	if rdb == nil {
		return ""
	}
	deadline := time.Now().Add(keyPoolWaitTimeout)
	for {
		keyID, err := acquireKeyFromPool(ctx, rdb, modelID)
		if err == nil && keyID != "" {
			return keyID
		}
		wait := time.Until(deadline)
		if wait <= 0 {
			return ""
		}
		poll := keyPoolRetryInterval
		if poll > wait {
			poll = wait
		}
		timer := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ""
		case <-timer.C:
		}
	}
}

const (
	keyPoolWaitTimeout   = 2 * time.Second
	keyPoolRetryInterval = 200 * time.Millisecond
)

// ErrNoAPIKeys 当模型没有任何 key 时返回
var ErrNoAPIKeys = fmt.Errorf("model has no api_keys configured")

// mapKeyIDToIndex 把 key ID（weknora:keypool:<model_id>:<idx>）转成数字索引。
func mapKeyIDToIndex(keyID string) (int, bool) {
	parts := strings.SplitN(keyID, ":", 4)
	if len(parts) < 4 {
		return 0, false
	}
	idx, err := strconv.Atoi(parts[3])
	if err != nil {
		return 0, false
	}
	return idx, true
}

// luaNumber 把 Lua 返回的数字（int64/float64/int）统一转 int。
func luaNumber(v interface{}) (int, bool) {
	switch n := v.(type) {
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	case int:
		return n, true
	default:
		return 0, false
	}
}

// httpStatusInErr 从 chat 客户端错误文本里提取 HTTP 状态码
// （形如 "API request failed with status 504: ..."）。提取不到返回 0。
var httpStatusRe = regexp.MustCompile(`status (\d{3})`)

func httpStatusFromErr(err error) int {
	if err == nil {
		return 0
	}
	var httpErr *api.HTTPError
	if errors.As(err, &httpErr) && httpErr != nil {
		return httpErr.StatusCode
	}
	m := httpStatusRe.FindStringSubmatch(err.Error())
	if m == nil {
		return 0
	}
	var code int
	fmt.Sscanf(m[1], "%d", &code)
	return code
}

// pooledChat 包一层 chat.Chat：调用命中 4xx/5xx 时让该 key 进入 per-key 退避。
// key 的选取（1.5s 冷却）在 rawChat 构造 client 时完成；这里只负责错误退避记账。
type pooledChat struct {
	inner   chat.Chat
	modelID string
	rdb     *redis.Client
	idx     string // 构造时选中的 key idx（空 = 未走池）
}

func (p *pooledChat) Chat(ctx context.Context, messages []chat.Message, opts *chat.ChatOptions) (*types.ChatResponse, error) {
	resp, err := p.inner.Chat(ctx, messages, opts)
	p.tripOnError(ctx, err)
	return resp, err
}

// GetModelID 透传底层 client 的模型 ID。
func (p *pooledChat) GetModelID() string {
	return p.inner.GetModelID()
}

// GetModelName 透传底层 client 的模型名。
func (p *pooledChat) GetModelName() string {
	return p.inner.GetModelName()
}

func (p *pooledChat) ChatStream(ctx context.Context, messages []chat.Message, opts *chat.ChatOptions) (<-chan types.StreamResponse, error) {
	ch, err := p.inner.ChatStream(ctx, messages, opts)
	p.tripOnError(ctx, err)
	// 已知限制：流建立后的中途 HTTP 错误以 channel 关闭收场（不含状态码文本），
	// 无法在此层触发 per-key 退避；连接级错误（初始 err）已覆盖。
	return ch, nil
}

// tripOnError 4xx/5xx → 该 key 指数退避（per-key，不影响其他 key）。
func (p *pooledChat) tripOnError(ctx context.Context, err error) {
	if p.idx == "" || p.rdb == nil || err == nil {
		return
	}
	if code := httpStatusFromErr(err); code >= 400 && code < 600 {
		tripKey(ctx, p.rdb, p.modelID, p.idx)
	}
}
