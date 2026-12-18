package service

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// keyPoolLuaScript 从 key pool 中原子挑选一个未冷却的 key ID。
// 返回 {1, idx} 表示成功并返回索引 idx（字符串，对应 model.Parameters.APIKeys[idx]}。
// 返回 {0, ""} 表示全部分入冷却中，稍后再试。
var keyPoolLuaScript = redis.NewScript(`
	local pool_key = KEYS[1] -- 形如 "weknora:keypool:<model_id>:<idx>"
	local now = tonumber(ARGV[1])
	local min_gap = tonumber(ARGV[2]) -- 1500 ms

	local h = redis.call("HGETALL", pool_key)
	if not h or #h == 0 then
		return {0, ""}
	end

	-- 遍历 hash: idx1, last1, idx2, last2, ...
	for i = 1, #h, 2 do
		local idx = h[i]
		local last_str = h[i+1]
		local last = tonumber(last_str)
		if last == nil then
			last = 0
		end
		if now - last >= min_gap then
			-- 原子更新 last_used 为 now
			redis.call("HSET", pool_key, idx, now)
			return {1, idx}
		end
	end

	return {0, ""}
`)

// acquireKeyFromPool 从全局 key pool 为 modelID 挑选一个可用的 key。
// 它会：1) 确保 pool hash 存在；2) 挑选一个满足 1.5s 冷却的 idx；3) 更新其 last_used。
// 若 pool 为空或全部分冷却，返回错误。
// 若 model 没有配置 api_keys，返回 ErrNoAPIKeys。
func acquireKeyFromPool(ctx context.Context, rdb *redis.Client, modelID string) (string, error) {
	poolKey := fmt.Sprintf("weknora:keypool:%s", modelID)
	now := time.Now().UnixMilli()
	// 尝试挑选 key
	res := keyPoolLuaScript.Run(ctx, rdb, []string{poolKey}, now, 1500)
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
	// Lua 整数经 go-redis 返回 int64，浮点返回 float64，两种都要能断言
	status, ok1 := luaNumber(arr[0])
	idx, ok2 := arr[1].(string)
	if !ok1 || !ok2 {
		return "", fmt.Errorf("unexpected acquire key result types")
	}
	if status != 1 {
		// 全部在冷却中
		return "", nil // caller can retry later
	}
	// 将 poolKey 与 idx 拼接成 keyID，供 mapKeyIDToIndex 使用
	keyID := fmt.Sprintf("%s:%s", poolKey, idx)
	return keyID, nil
}

// ensurePoolScript 为缺失的 idx 补初始值 0，已存在的 idx（带冷却时间戳）不动。
// HSETNX = hash set if not exist：真正的幂等初始化。
var ensurePoolScript = redis.NewScript(`
	local pool_key = KEYS[1]
	local count = tonumber(ARGV[1])
	for i = 0, count - 1 do
		redis.call('HSETNX', pool_key, i, '0')
	end
	return count
`)

// EnsureKeyPoolInitialized 确保 pool hash 覆盖 idx 0..keyCount-1。
// hash 不存在时整池初始化；已存在时只补齐新增的 idx（key 数量增长场景），
// 已有的 idx 及其 last_used 时间戳保持不变（不重置冷却）。
// 注意：不能用 pipeline HSet —— HSet 是覆盖语义，会把已有冷却时间戳清零。
func EnsureKeyPoolInitialized(ctx context.Context, rdb *redis.Client, modelID string, keyCount int) error {
	if keyCount <= 0 {
		return nil
	}
	poolKey := fmt.Sprintf("weknora:keypool:%s", modelID)
	if err := ensurePoolScript.Run(ctx, rdb, []string{poolKey}, keyCount).Err(); err != nil {
		return fmt.Errorf("redis init pool error: %w", err)
	}
	return nil
}

// ReleaseKeyFromPool 将 key 的 last_user 重置为 0（释放），使其立即可再次被抢占。
// 通常不需要，因为 acquire 时已写入 now，冷却 1.5s 自动生效。
// 保留以备后续需要强制提前可用。
func ReleaseKeyFromPool(ctx context.Context, rdb *redis.Client, modelID string, idx string) error {
	poolKey := fmt.Sprintf("weknora:keypool:%s", modelID)
	_, err := rdb.HSet(ctx, poolKey, idx, "0").Result()
	return err
}

// acquireKeyWithWait 阻塞等待一个可用的 key（用户选择的策略 C）。
// 全部 key 都在冷却时轮询等待，直到有 key 可用、ctx 取消或超时。
// 超时/出错时返回空串，调用方应回退到单 key。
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
		// 全部分冷却中：等一小会儿再试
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

// keyPoolWaitTimeout / keyPoolRetryInterval 控制阻塞等待行为：
// 最多等 2s，每 200ms 重试一次。超时后调用方回退到单 key。
const (
	keyPoolWaitTimeout  = 2 * time.Second
	keyPoolRetryInterval = 200 * time.Millisecond
)

// ErrNoAPIKeys 当模型没有任何 key 时返回
var ErrNoAPIKeys = fmt.Errorf("model has no api_keys configured")

// mapKeyIDToIndex 将 key pool 返回的 key ID（形如 "weknora:keypool:<model_id>:<idx>"）转换为数字索引。
func mapKeyIDToIndex(keyID string) (int, bool) {
	parts := strings.SplitN(keyID, ":", 4)
	if len(parts) < 4 {
		return 0, false
	}
	idxStr := parts[3]
	idx, err := strconv.Atoi(idxStr)
	if err != nil {
		return 0, false
	}
	return idx, true
}

// luaNumber 把 Lua 脚本返回的数字（int64 或 float64）统一转成 int。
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
