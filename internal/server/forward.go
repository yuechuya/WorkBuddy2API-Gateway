package server

// forward.go 通用前缀反代通道（2026-11 合入）。
//
// 设计：trae2api / doubao2api / chat2api / loomy2api 等旁路反代服务都是 OpenAI
// 兼容端点，但各自绑定不同上游、账号池互不相通，代码级合并等于重写；故采用
// 「独立进程 + 网关按模型前缀转发」的合并方式：model 带 "<prefix>:" 的
// /v1/chat/completions 请求整体转交给对应服务实例，其余零改动。
//
// 与既有 cn:/global: realm 前缀体系同构：<prefix>: 不进本网关的选号/冷却/记账
// 管线（各服务自带账号池与治理）。/v1/messages（anthropic）入站不支持前缀
// 转发（旁路服务只认 OpenAI 协议）。前缀表来自 config.forward，键即前缀名
//（小写字母/数字/连字符，不得为 cn/global，改动需重启）。

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// ForwardTarget 一个旁路反代服务的描述（config.forward 的值）。
type ForwardTarget struct {
	// BaseURL 服务实例地址，形如 "http://127.0.0.1:7867"（无尾斜杠）。
	BaseURL string
	// APIKey 服务的 API key；空 = 不带 Authorization（服务未设 key 时）。
	APIKey string
	// PathPrefix URL 路径密钥前缀（chat2api 的 API_PREFIX 模式）：非空时出站路径
	// 变为 "/<path_prefix>/v1/..."。适合用路径段做鉴权的服务；普通 Bearer 服务留空。
	PathPrefix string
	// Client 出站 HTTP 客户端；SSE 场景不得设整体 Timeout（流由请求 ctx 生命周期控制）。
	Client *http.Client
}

// joinForwardPath 拼 BaseURL + [PathPrefix] + path。
func joinForwardPath(t *ForwardTarget, path string) string {
	base := strings.TrimRight(t.BaseURL, "/")
	if t.PathPrefix != "" {
		base += "/" + strings.Trim(t.PathPrefix, "/")
	}
	return base + path
}

// forwardModelName 解析 "<prefix>:<bare>"；前缀在转发表中时返回 (target, bare, true)。
// 前缀匹配全表精确键（大小写敏感，与 cn:/global: 同风格）。
func (h *Handler) forwardModelName(model string) (*ForwardTarget, string, bool) {
	idx := strings.IndexByte(model, ':')
	if idx < 0 {
		return nil, model, false
	}
	prefix, bare := model[:idx], model[idx+1:]
	if h.cfg.Forwards == nil {
		return nil, model, false
	}
	if t, ok := h.cfg.Forwards[prefix]; ok {
		return t, bare, true
	}
	return nil, model, false
}

// forwardPrefixes 返回当前转发表键的稳定排序（/v1/models 合并顺序可复现）。
func (h *Handler) forwardPrefixes() []string {
	if h.cfg.Forwards == nil {
		return nil
	}
	out := make([]string, 0, len(h.cfg.Forwards))
	for k := range h.cfg.Forwards {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// forwardChat 把 OpenAI chat/completions 请求体转发给旁路服务，响应全量透传
// （含 SSE 流式：按块 flush）。model 字段重写为剥掉前缀的裸名——前缀是网关侧
// 路由协议，旁路服务只认裸名。
func (h *Handler) forwardChat(w http.ResponseWriter, r *http.Request, body []byte, t *ForwardTarget, bareModel string) {
	if t == nil || t.BaseURL == "" {
		writeOpenAIError(w, http.StatusNotImplemented, "forward_disabled",
			"forward target has no base_url (check config.forward)")
		return
	}

	// 重写 body.model 为裸名；其余字段（messages/stream/tools/temperature…）逐字保留。
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "body is not valid JSON: "+err.Error())
		return
	}
	payload["model"] = bareModel
	out, err := json.Marshal(payload)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "re-encode body: "+err.Error())
		return
	}

	target := joinForwardPath(t, "/v1/chat/completions")
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(out))
	if err != nil {
		writeOpenAIError(w, http.StatusBadGateway, "forward_request", "build request: "+err.Error())
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", r.Header.Get("Accept"))
	if t.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+t.APIKey)
	}

	client := t.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		writeOpenAIError(w, http.StatusBadGateway, "forward_unreachable",
			"service at "+t.BaseURL+" unreachable: "+err.Error())
		return
	}
	defer resp.Body.Close()

	// 响应透传：状态码 + Content-Type 原样回写；SSE 按块 flush 保证流式语义。
	for k, vs := range resp.Header {
		if strings.EqualFold(k, "Content-Length") || strings.EqualFold(k, "Connection") {
			continue // 长度由透传过程自然决定；连接语义由本网关接管
		}
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 32*1024)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return // 客户端断开：取消 ctx 即断上游
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if rerr != nil {
			return // io.EOF 正常结束；其余错误（上游中断）同样终止透传
		}
	}
}

// forwardModelsCache 每个前缀的模型列表短缓存：/v1/models 每次都打旁路服务会
// 拖慢模型列表响应；30s TTL 足够面板/客户端轮询用，实例重启也能很快收敛。
type forwardModelsCache struct {
	mu    sync.Mutex
	until map[string]time.Time
	ids   map[string][]string
	err   map[string]bool
}

var fwdCache forwardModelsCache

// forwardModelIDs 拉取某前缀旁路服务的 /v1/models，id 加前缀返回。
// 失败返回 nil（调用方静默跳过：实例没起/没配时模型列表照常出，只少该段）。
func (h *Handler) forwardModelIDs(ctx context.Context, prefix string) []string {
	t := h.cfg.Forwards[prefix]
	if t == nil || t.BaseURL == "" {
		return nil
	}
	fwdCache.mu.Lock()
	if fwdCache.until == nil {
		fwdCache.until, fwdCache.ids, fwdCache.err = map[string]time.Time{}, map[string][]string{}, map[string]bool{}
	}
	if now := time.Now(); now.Before(fwdCache.until[prefix]) {
		ids, hadErr := fwdCache.ids[prefix], fwdCache.err[prefix]
		fwdCache.mu.Unlock()
		if hadErr {
			return nil
		}
		return ids
	}
	fwdCache.mu.Unlock()

	ids, err := h.fetchForwardModels(ctx, prefix, t)
	fwdCache.mu.Lock()
	fwdCache.until[prefix] = time.Now().Add(30 * time.Second)
	if err != nil {
		fwdCache.ids[prefix], fwdCache.err[prefix] = nil, true
	} else {
		fwdCache.ids[prefix], fwdCache.err[prefix] = ids, false
	}
	fwdCache.mu.Unlock()
	if err != nil {
		return nil
	}
	return ids
}

func (h *Handler) fetchForwardModels(ctx context.Context, prefix string, t *ForwardTarget) ([]string, error) {
	target := joinForwardPath(t, "/v1/models")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	if t.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+t.APIKey)
	}
	var transport http.RoundTripper
	if t.Client != nil {
		transport = t.Client.Transport
	}
	client := &http.Client{Timeout: 10 * time.Second, Transport: transport}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, io.EOF // 非 200 一律按不可用处理，不区分细节（模型列表不需要）
	}
	var parsed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&parsed); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(parsed.Data))
	for _, m := range parsed.Data {
		if m.ID == "" {
			continue
		}
		ids = append(ids, prefix+":"+m.ID)
	}
	return ids, nil
}
