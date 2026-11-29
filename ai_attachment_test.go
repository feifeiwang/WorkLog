package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestBuildAIAttachmentContextTextFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "说明.txt")
	if err := os.WriteFile(path, []byte("充电异常原因是线材接触不良。"), 0644); err != nil {
		t.Fatal(err)
	}
	got, links, err := buildAIAttachmentContext([]string{path}, 1000)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"说明.txt", "充电异常原因是线材接触不良。", "【附件内容开始】"} {
		if !strings.Contains(got, want) {
			t.Fatalf("附件上下文缺少 %q：%s", want, got)
		}
	}
	if len(links) != 1 || links[0].Path != path {
		t.Fatalf("附件链接不正确：%+v", links)
	}
}

func TestBuildAIAttachmentContextFolderListsNamesOnly(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("SECRET_CONTENT_A"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sub", "b.md"), []byte("SECRET_CONTENT_B"), 0644); err != nil {
		t.Fatal(err)
	}
	got, links, err := buildAIAttachmentContext([]string{root}, 2000)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"a.txt", "sub/b.md", "共 2 个文件"} {
		if !strings.Contains(got, want) {
			t.Fatalf("文件夹清单缺少 %q：%s", want, got)
		}
	}
	for _, unwanted := range []string{"SECRET_CONTENT_A", "SECRET_CONTENT_B"} {
		if strings.Contains(got, unwanted) {
			t.Fatalf("文件夹附件不应发送文件正文：%s", got)
		}
	}
	if len(links) != 1 || links[0].Path != root {
		t.Fatalf("文件夹链接不正确：%+v", links)
	}
}

func TestBuildAIAttachmentContextBinaryMetadataOnly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "图片.png")
	if err := os.WriteFile(path, []byte{0x89, 'P', 'N', 'G', 0, 1, 2, 3}, 0644); err != nil {
		t.Fatal(err)
	}
	got, _, err := buildAIAttachmentContext([]string{path}, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "二进制文件") || !strings.Contains(got, "图片.png") {
		t.Fatalf("二进制附件信息不正确：%s", got)
	}
}

func TestBuildAIAttachmentContextRejectsOverBudget(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "long.txt")
	if err := os.WriteFile(path, []byte(strings.Repeat("甲", 200)), 0644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := buildAIAttachmentContext([]string{path}, 50); err == nil || !strings.Contains(err.Error(), "超出") {
		t.Fatalf("超限附件应报错：%v", err)
	}
}

func TestBuildAIAttachmentContextMissingPath(t *testing.T) {
	if _, _, err := buildAIAttachmentContext([]string{filepath.Join(t.TempDir(), "missing.txt")}, 1000); err == nil {
		t.Fatal("不存在的附件应报错")
	}
}

func TestBuildAIAttachmentContextDeduplicates(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(path, []byte("hello"), 0644); err != nil {
		t.Fatal(err)
	}
	_, links, err := buildAIAttachmentContext([]string{path, path}, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if len(links) != 1 {
		t.Fatalf("重复附件应去重：%+v", links)
	}
}

func TestStrictAIBudgetDoesNotSendRequest(t *testing.T) {
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		writeAIResponse(t, w, "不应到达")
	}))
	defer server.Close()
	client, err := NewAIClient(AISettings{BaseURL: server.URL, APIPath: "/chat/completions", Model: "m", ContextTokens: 512}, "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.WithStrictInputBudget().Chat(context.Background(), []AIChatMessage{{Role: "user", Content: strings.Repeat("x", 2000)}})
	if err == nil || !strings.Contains(err.Error(), "未发送") {
		t.Fatalf("超限应提示且不发请求：%v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 0 {
		t.Fatalf("超限时仍然发出了 %d 个请求", got)
	}
}

func TestStrictAIBudgetAllowsRequest(t *testing.T) {
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		writeAIResponse(t, w, "正常回复")
	}))
	defer server.Close()
	client, err := NewAIClient(AISettings{BaseURL: server.URL, APIPath: "/chat/completions", Model: "m", ContextTokens: 4096}, "")
	if err != nil {
		t.Fatal(err)
	}
	reply, err := client.WithStrictInputBudget().Chat(context.Background(), []AIChatMessage{{Role: "user", Content: "你好"}})
	if err != nil || reply != "正常回复" {
		t.Fatalf("预算内请求应正常：reply=%q err=%v", reply, err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("请求次数不正确：%d", got)
	}
}

func TestStrictGenerateDoesNotRetryContextLengthError(t *testing.T) {
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"maximum context length is 1792 tokens","type":"invalid_request_error"}}`))
	}))
	defer server.Close()
	client, err := NewAIClient(AISettings{BaseURL: server.URL, APIPath: "/chat/completions", Model: "m", ContextTokens: 4096}, "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.WithStrictInputBudget().Generate(context.Background(), "请根据附件整理成记事", nil, time.Now())
	if err == nil || !strings.Contains(err.Error(), "Context Length") {
		t.Fatalf("应返回模型上下文超限错误：%v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("严格模式上下文超限时不应降级重发，实际请求 %d 次", got)
	}
}

func TestAIChatMessageAttachmentsNotSerialized(t *testing.T) {
	raw, err := json.Marshal(AIChatMessage{Role: "user", Content: "正文", Attachments: []Link{{Name: "a.txt", Path: "C:\\a.txt"}}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "a.txt") || strings.Contains(string(raw), "Attachments") {
		t.Fatalf("附件元数据不应进入模型请求：%s", raw)
	}
}

func TestItemFromAIDraftCopiesLinks(t *testing.T) {
	oldApp := app
	defer func() { app = oldApp }()
	app = &appState{data: &StoreData{}}
	links := []Link{{Name: "a.txt", Path: "C:\\a.txt"}}
	item, ok := itemFromAIDraft(AIDraft{Type: TypeNote, Text: "测试", Date: "2026-11-29", Time: "10:00:00", Links: links})
	if !ok {
		t.Fatal("草稿转换失败")
	}
	if len(item.Links) != 1 || item.Links[0].Path != links[0].Path {
		t.Fatalf("草稿附件没有复制到记录：%+v", item.Links)
	}
	item.Links[0].Path = "changed"
	if links[0].Path == "changed" {
		t.Fatal("记录附件与草稿附件不应共享底层数组")
	}
}

func TestLiveLMStudioWithAttachment(t *testing.T) {
	if os.Getenv("WORKLOG_LIVE_LMSTUDIO") != "1" {
		t.Skip("设置 WORKLOG_LIVE_LMSTUDIO=1 后运行本地 LM Studio 附件集成测试")
	}
	client, err := NewAIClient(AISettings{
		BaseURL: os.Getenv("WORKLOG_LIVE_AI_BASE_URL"),
		APIPath: "/chat/completions",
		Model:   os.Getenv("WORKLOG_LIVE_AI_MODEL"),
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "附件.txt")
	if err := os.WriteFile(path, []byte("项目124A的充电异常已确认是线材接触不良，更换线材后复测通过。"), 0644); err != nil {
		t.Fatal(err)
	}
	attachment, _, err := buildAIAttachmentContext([]string{path}, aiBudgetChars(client.settings))
	if err != nil {
		t.Fatal(err)
	}
	reply, err := client.WithStrictInputBudget().Chat(context.Background(), []AIChatMessage{
		{Role: "system", Content: aiFastInstruction + "请根据附件用一句话回答原因。"},
		{Role: "user", Content: "124A 充电异常的原因是什么？\n\n" + attachment},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(reply, "线材") {
		t.Fatalf("模型没有利用附件回答：%s", reply)
	}
}
