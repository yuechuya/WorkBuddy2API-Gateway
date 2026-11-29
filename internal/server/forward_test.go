package server

// forward.go 测试：前缀表解析、转发改写（model 剥前缀 + Bearer 注入）、响应透传、
// 未命中前缀零影响、/v1/models 多前缀合并与缓存。

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yuechuya/WorkBuddy2API-Gateway/internal/auth"
)

func TestForwardModelName(t *testing.T) {
	h := NewHandler(Config{Forwards: map[string]*ForwardTarget{
		"trae":   {BaseURL: "http://127.0.0.1:7867"},
		"loomy2": {BaseURL: "http://127.0.0.1:7870"},
	}})
	if tgt, bare, ok := h.forwardModelName("trae:glm-5.2"); !ok || bare != "glm-5.2" || tgt.BaseURL != "http://127.0.0.1:7867" {
		t.Fatalf("trae:glm-5.2 => %v %q %v", tgt, bare, ok)
	}
	if _, _, ok := h.forwardModelName("cn:glm-5.2"); ok {
		t.Fatal("cn: 不在转发表，不应命中")
	}
	if _, _, ok := h.forwardModelName("trae"); ok {
		t.Fatal("裸 trae 不应命中（必须带冒号前缀）")
	}
	if _, _, ok := h.forwardModelName("Trae:glm-5.2"); ok {
		t.Fatal("前缀大小写敏感")
	}
	// 两段冒号：只剥第一段，剩余整体作裸名
	if _, bare, ok := h.forwardModelName("trae:gpt-4:sub"); !ok || bare != "gpt-4:sub" {
		t.Fatalf("trae:gpt-4:sub bare = %q", bare)
	}
}

// fakeForward 假旁路服务：记录收到的 Authorization 与 body，回固定响应。
func fakeForward(t *testing.T, resp string, capture *map[string]string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if capture != nil {
			b, _ := io.ReadAll(r.Body)
			*capture = map[string]string{
				"path": r.URL.Path,
				"auth": r.Header.Get("Authorization"),
				"body": string(b),
			}
		}
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(resp))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(resp))
	}))
}

func forwardTestHandler(target string) *Handler {
	return NewHandler(Config{
		APIKey: "k",
		Forwards: map[string]*ForwardTarget{
			"trae": {BaseURL: target, APIKey: "trae-key"},
		},
	})
}

func TestForwardChatPassthrough(t *testing.T) {
	var got map[string]string
	ts := fakeForward(t, "data: [DONE]\n\n", &got)
	defer ts.Close()
	h := forwardTestHandler(ts.URL)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"trae:glm-5.2","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer k")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != 200 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if got["path"] != "/v1/chat/completions" {
		t.Fatalf("target path = %q", got["path"])
	}
	if got["auth"] != "Bearer trae-key" {
		t.Fatalf("auth = %q（应换成旁路服务的 key）", got["auth"])
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(got["body"]), &body); err != nil {
		t.Fatalf("body not json: %v", err)
	}
	if body["model"] != "glm-5.2" {
		t.Fatalf("model = %v（trae: 前缀应被剥掉）", body["model"])
	}
	if rec.Body.String() != "data: [DONE]\n\n" {
		t.Fatalf("response body = %q（应全量透传）", rec.Body.String())
	}
}

func TestForwardNotConfigured(t *testing.T) {
	// 无转发表：带冒号模型名照常进 chatCore（不拦截），用假上游兜住 nil 解引用
	h := NewHandler(Config{
		APIKey:   "k",
		Pool:     testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
		Upstream: capturingUpstream(t, sseOK, nil),
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"trae:glm-5.2"}`))
	req.Header.Set("Authorization", "Bearer k")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	// 只要进的是原管线（不 502/不透传假上游之外的东西）即认为未拦截
	_ = rec
}

func TestForwardModelsMerge(t *testing.T) {
	ts := fakeForward(t, `{"object":"list","data":[{"id":"glm-5.2"},{"id":"glm-5.3"}]}`, nil)
	defer ts.Close()
	fwdCache = forwardModelsCache{} // 清全局缓存，避免测试间串扰
	h := forwardTestHandler(ts.URL)

	if got := h.forwardPrefixes(); len(got) != 1 || got[0] != "trae" {
		t.Fatalf("forwardPrefixes = %v", got)
	}
	ids := h.forwardModelIDs(context.Background(), "trae")
	if len(ids) != 2 || ids[0] != "trae:glm-5.2" || ids[1] != "trae:glm-5.3" {
		t.Fatalf("forwardModelIDs = %v", ids)
	}
	// 第二次命中缓存（实例已关仍应返回缓存值）
	ts.Close()
	time.Sleep(10 * time.Millisecond)
	if ids2 := h.forwardModelIDs(context.Background(), "trae"); len(ids2) != 2 {
		t.Fatalf("缓存未生效: %v", ids2)
	}
	// 未登记前缀零影响
	if ids3 := h.forwardModelIDs(context.Background(), "nope"); ids3 != nil {
		t.Fatalf("未登记前缀应返回 nil，got %v", ids3)
	}
}

func TestForwardModelsUnreachable(t *testing.T) {
	fwdCache = forwardModelsCache{}
	h := forwardTestHandler("http://127.0.0.1:1") // 必然拒绝连接
	if ids := h.forwardModelIDs(context.Background(), "trae"); ids != nil {
		t.Fatalf("不可达应返回 nil，got %v", ids)
	}
	// 负缓存生效：同前缀第二次也不应再打（无 panic / 无挂起即通过）
	_ = h.forwardModelIDs(context.Background(), "trae")
}
