package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"gohl"
)

func TestAIEndpoint(t *testing.T) {
	cases := []struct {
		base string
		path string
		want string
	}{
		{"http://host:20098/v1", "/chat/completions", "http://host:20098/v1/chat/completions"},
		{"http://host:20098/v1/", "chat/completions", "http://host:20098/v1/chat/completions"},
		{"http://host:20098", "/v1/chat/completions", "http://host:20098/v1/chat/completions"},
		{"http://host:20098/v1/chat/completions", "/chat/completions", "http://host:20098/v1/chat/completions"},
	}
	for _, tc := range cases {
		got, err := (AISettings{BaseURL: tc.base, APIPath: tc.path, Model: "m"}).Endpoint()
		if err != nil || got != tc.want {
			t.Fatalf("Endpoint(%q, %q) = %q, %v; want %q", tc.base, tc.path, got, err, tc.want)
		}
	}
	if _, err := (AISettings{BaseURL: "host:20098", APIPath: "/chat/completions", Model: "m"}).Endpoint(); err == nil {
		t.Fatal("缺少协议应报错")
	}
}

func writeAIResponse(t *testing.T, w http.ResponseWriter, content string) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"choices": []map[string]interface{}{{"message": map[string]string{"content": content}}},
	})
}

func TestAIChatRequestAndAuth(t *testing.T) {
	var gotPath, gotAuth, gotModel string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		var req aiChatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		gotModel = req.Model
		writeAIResponse(t, w, "你好")
	}))
	defer server.Close()
	client, err := NewAIClient(AISettings{BaseURL: server.URL + "/v1", APIPath: "/chat/completions", Model: "qwen"}, "secret")
	if err != nil {
		t.Fatal(err)
	}
	reply, err := client.Chat(context.Background(), []AIChatMessage{{Role: "user", Content: "hi"}})
	if err != nil || reply != "你好" {
		t.Fatalf("Chat = %q, %v", reply, err)
	}
	if gotPath != "/v1/chat/completions" || gotAuth != "Bearer secret" || gotModel != "qwen" {
		t.Fatalf("请求不正确: path=%q auth=%q model=%q", gotPath, gotAuth, gotModel)
	}
}

func TestClosedThinkingPrefillScope(t *testing.T) {
	cases := []struct {
		name  string
		base  string
		model string
		want  bool
	}{
		{"local IPv4", "http://127.0.0.1:1234/v1", "qwen3.5-9b", true},
		{"local hostname", "http://localhost:1234/v1", "Qwen/Qwen3.5-9B", true},
		{"local IPv6", "http://[::1]:1234/v1", "qwen3.5-9b", true},
		{"remote", "http://192.168.1.10:1234/v1", "qwen3.5-9b", false},
		{"other local model", "http://127.0.0.1:1234/v1", "llama-3.2", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := thinkingPrefill(AISettings{BaseURL: tc.base, Model: tc.model}) == closedThinkPrefill; got != tc.want {
				t.Fatalf("thinkingPrefill() = %v; want %v", got, tc.want)
			}
		})
	}
}

func TestAIChatLocalQwen35UsesClosedThinkingPrefill(t *testing.T) {
	var got aiChatRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		writeAIResponse(t, w, `{"reply":"已整理","items":[]}`)
	}))
	defer server.Close()
	client, err := NewAIClient(AISettings{BaseURL: server.URL + "/v1", APIPath: "/chat/completions", Model: "qwen3.5-9b"}, "")
	if err != nil {
		t.Fatal(err)
	}
	input := []AIChatMessage{{Role: "user", Content: "整理一下"}}
	if _, err := client.Chat(context.Background(), input); err != nil {
		t.Fatal(err)
	}
	if len(input) != 1 {
		t.Fatalf("原始消息被修改: %+v", input)
	}
	if len(got.Messages) != 2 || got.Messages[1].Role != "assistant" || got.Messages[1].Content != "<think></think>\n\n" {
		t.Fatalf("本地 Qwen3.5 未使用空思考块: %+v", got.Messages)
	}
}

func TestAIChatHTTPError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"invalid key"}}`))
	}))
	defer server.Close()
	client, _ := NewAIClient(AISettings{BaseURL: server.URL, APIPath: "/chat/completions", Model: "m"}, "bad")
	_, err := client.Chat(context.Background(), []AIChatMessage{{Role: "user", Content: "hi"}})
	if err == nil || !strings.Contains(err.Error(), "认证失败") || !strings.Contains(err.Error(), "invalid key") {
		t.Fatalf("错误信息不友好: %v", err)
	}
}

func TestAIGenerateNormalizesDrafts(t *testing.T) {
	var got aiChatRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		writeAIResponse(t, w, "```json\n"+`{"reply":"已整理","items":[{"type":"todo","text":"复测报告","priority":"urgent","dueDate":"2026-12-01","projectIds":["研发-124","不存在"],"subTodos":["A","A"]},{"type":"note","text":"已排查充电异常"}]}`+"\n```")
	}))
	defer server.Close()
	client, _ := NewAIClient(AISettings{BaseURL: server.URL, APIPath: "/chat/completions", Model: "m"}, "")
	projects := []AIProjectOption{
		{ID: "研发-124", Name: "124A", Category: "研发", Aliases: []string{"124A充电"}},
		{ID: "研发-125", Name: "125B", Category: "研发"},
	}
	gen, err := client.Generate(context.Background(), "周五前交复测报告，比较急", projects, time.Date(2026, 11, 28, 10, 0, 0, 0, time.Local))
	if err != nil {
		t.Fatal(err)
	}
	if gen.Reply != "已整理" || len(gen.Items) != 2 {
		t.Fatalf("生成结果不正确: %+v", gen)
	}
	todo := gen.Items[0]
	if todo.Type != TypeTodo || todo.Priority != "urgent" || todo.DueTime != "17:00:00" || len(todo.ProjectIDs) != 1 || todo.ProjectIDs[0] != "研发-124" || len(todo.SubTodos) != 1 {
		t.Fatalf("待办归一化不正确: %+v", todo)
	}
	if gen.Items[1].Date != "2026-11-28" || gen.Items[1].Time != "10:00:00" {
		t.Fatalf("默认时间不正确: %+v", gen.Items[1])
	}
	if len(got.Messages) == 0 || got.Messages[0].Role != "system" {
		t.Fatalf("生成请求缺少系统提示词: %+v", got.Messages)
	}
	system := got.Messages[0].Content
	for _, want := range []string{"禁止深入思考", "选择题，不是填空", "同时生成 note 和 todo", "今天完成了装配，明天继续调试", "研发-124", "124A", "124A充电", "研发-125", "125B", "语音转写"} {
		if !strings.Contains(system, want) {
			t.Fatalf("系统提示词缺少 %q: %s", want, system)
		}
	}
}

func TestNormalizeAIProjectRefs(t *testing.T) {
	projects := []AIProjectOption{
		{ID: "研发-124", Name: "124A", Category: "研发", Aliases: []string{"124A充电", "一二四A"}},
		{ID: "研发-125", Name: "125B", Category: "研发"},
		{ID: "生产-124", Name: "124A", Category: "生产"},
	}
	got := normalizeAIProjectRefs([]string{"研发-124", "124-a", "124A充电", "研发-125", "不存在", "研发-124"}, projects)
	want := []string{"研发-124", "研发-125"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("项目引用归一化不正确: got=%v want=%v", got, want)
	}
	// “124A”同时属于研发和生产，模型只返回名称时不应擅自选定。
	if got := normalizeAIProjectRefs([]string{"124A"}, projects); len(got) != 0 {
		t.Fatalf("有歧义的项目名称不应自动匹配: %v", got)
	}
}

func TestAIConversationSystemIncludesProjectsAndFastInstruction(t *testing.T) {
	system := aiConversationSystem([]AIProjectOption{{ID: "研发-124", Name: "124A", Category: "研发", Aliases: []string{"一二四A"}}})
	for _, want := range []string{"禁止深入思考", "研发-124", "124A", "一二四A", "语音转写"} {
		if !strings.Contains(system, want) {
			t.Fatalf("对话系统提示词缺少 %q: %s", want, system)
		}
	}
}

func TestAISendShortcutRequiresShiftControlEnter(t *testing.T) {
	shortcut := uint32(gohl.CONTROL_KEY_PRESSED | gohl.SHIFT_KEY_PRESSED)
	cases := []struct {
		name               string
		cmd, key, altState uint32
		want               bool
	}{
		{"Ctrl+Shift+Enter", gohl.KEY_DOWN, 0x0D, shortcut, true},
		{"Enter only", gohl.KEY_DOWN, 0x0D, 0, false},
		{"Ctrl+Enter", gohl.KEY_DOWN, 0x0D, uint32(gohl.CONTROL_KEY_PRESSED), false},
		{"Shift+Enter", gohl.KEY_DOWN, 0x0D, uint32(gohl.SHIFT_KEY_PRESSED), false},
		{"Ctrl+Shift+Space", gohl.KEY_DOWN, 0x20, shortcut, false},
		{"key up", gohl.KEY_UP, 0x0D, shortcut, false},
		{"key char", gohl.KEY_CHAR, 0x0D, shortcut, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isAISendKeyEvent(tc.cmd, tc.key, tc.altState); got != tc.want {
				t.Fatalf("isAISendKeyEvent() = %v; want %v", got, tc.want)
			}
		})
	}
}

func TestAIProjectOptionsIncludesAllProjectsAndAliases(t *testing.T) {
	oldApp := app
	defer func() { app = oldApp }()
	app = &appState{data: &StoreData{
		Categories: []Category{
			{Name: "研发", Projects: []Project{{ID: "研发-124", Name: "124A"}, {ID: "研发-125", Name: "125B"}}},
			{Name: "生产", Projects: []Project{{ID: "生产-126", Name: "126C"}}},
		},
		ProjectAliases: map[string][]string{"研发-124": {"一二四A", "124A充电"}},
	}}
	got := aiProjectOptions()
	if len(got) != 3 {
		t.Fatalf("项目选项数量不正确: %+v", got)
	}
	if got[0].ID != "研发-124" || got[0].Name != "124A" || strings.Join(got[0].Aliases, "|") != "一二四A|124A充电" || got[2].ID != "生产-126" {
		t.Fatalf("项目选项内容不正确: %+v", got)
	}
}

func TestAISearchValidatesSourceIDs(t *testing.T) {
	var got aiChatRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		writeAIResponse(t, w, `{"answer":"23 日修复了充电异常。","recordIds":["n1","编造ID"]}`)
	}))
	defer server.Close()
	client, _ := NewAIClient(AISettings{BaseURL: server.URL, APIPath: "/chat/completions", Model: "m"}, "")
	records := []SearchRecord{{ID: "n1", Kind: "note", Text: "修复充电异常", Date: "2026-10-23 10:00:00", Project: "124A"}}
	projects := []AIProjectOption{{ID: "研发-124", Name: "124A", Category: "研发", Aliases: []string{"一二四A"}}}
	result, err := client.Search(context.Background(), "一二四A 充电异常怎么解决的", records, projects, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Result.RecordIDs) != 1 || result.Result.RecordIDs[0] != "n1" || result.SentCount != 1 {
		t.Fatalf("搜索结果不正确: %+v", result)
	}
	if len(got.Messages) == 0 {
		t.Fatal("搜索请求没有消息")
	}
	for _, want := range []string{"禁止深入思考", "只能依据下面给出的记录回答", "recordIds", "#n1"} {
		if !strings.Contains(got.Messages[0].Content+got.Messages[1].Content, want) {
			t.Fatalf("搜索提示词缺少 %q: %s", want, got.Messages[0].Content)
		}
	}
}

// 模型没标来源时保留回答，并把本次下发的记录作为“推断来源”展示
func TestAISearchInfersSourcesWhenModelOmitsIDs(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeAIResponse(t, w, `{"answer":"23 日修复了充电异常。","recordIds":[]}`)
	}))
	defer server.Close()
	client, _ := NewAIClient(AISettings{BaseURL: server.URL, APIPath: "/chat/completions", Model: "m"}, "")
	records := []SearchRecord{{ID: "n1", Kind: "note", Text: "修复充电异常", Date: "2026-10-23 10:00:00", Project: "124A"}}
	result, err := client.Search(context.Background(), "充电异常怎么解决的", records, []AIProjectOption{{ID: "研发-124", Name: "124A", Category: "研发"}}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !result.SourcesInferred || len(result.Result.RecordIDs) != 1 || result.Result.RecordIDs[0] != "n1" {
		t.Fatalf("未标注来源时处理不正确: %+v", result)
	}

	// “没有找到”时不硬塞来源
	server2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeAIResponse(t, w, `{"answer":"现有记录中没有找到相关信息","recordIds":[]}`)
	}))
	defer server2.Close()
	c2, _ := NewAIClient(AISettings{BaseURL: server2.URL, APIPath: "/chat/completions", Model: "m"}, "")
	r2, err := c2.Search(context.Background(), "无关问题", records, nil, time.Now())
	if err != nil || len(r2.Result.RecordIDs) != 0 || r2.SourcesInferred {
		t.Fatalf("无结果回答处理不正确: %+v %v", r2, err)
	}
}

func TestLocalSearchFallback(t *testing.T) {
	records := []SearchRecord{
		{ID: "old", Kind: "note", Text: "修复登录问题", Date: "2026-01-01 09:00:00"},
		{ID: "new", Kind: "note", Text: "采购显示器", Date: "2026-11-01 09:00:00"},
	}
	got := LocalSearchFallback(records, "登录", 5)
	if len(got) != 2 || got[0].ID != "old" {
		t.Fatalf("本地搜索排序不正确: %+v", got)
	}
}

func TestLiveLMStudio(t *testing.T) {
	if os.Getenv("WORKLOG_LIVE_LMSTUDIO") != "1" {
		t.Skip("设置 WORKLOG_LIVE_LMSTUDIO=1 后运行本地 LM Studio 集成测试")
	}
	client, err := NewAIClient(AISettings{
		BaseURL: os.Getenv("WORKLOG_LIVE_AI_BASE_URL"),
		APIPath: "/chat/completions",
		Model:   os.Getenv("WORKLOG_LIVE_AI_MODEL"),
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	if message, err := client.TestConnection(context.Background()); err != nil || !strings.Contains(message, "连接成功") {
		t.Fatalf("连接测试失败: message=%q err=%v", message, err)
	}
	now := time.Date(2026, 11, 28, 15, 0, 0, 0, time.Local)
	projects := []AIProjectOption{
		{ID: "研发-124", Name: "124A", Category: "研发", Aliases: []string{"124A充电", "一二四A"}},
		{ID: "研发-125", Name: "125B", Category: "研发"},
	}
	gen, err := client.Generate(context.Background(), "今天下午和测试排查了一二四A充电异常，最后确认是线材问题；另外周五前要给出复测报告，比较急。", projects, now)
	if err != nil {
		t.Fatalf("自然语言生成失败: %v", err)
	}
	if len(gen.Items) != 2 || gen.Items[0].Type != TypeNote || gen.Items[1].Type != TypeTodo || gen.Items[1].Priority != "urgent" {
		t.Fatalf("生成结果不符合预期: %+v", gen)
	}
	for i, item := range gen.Items {
		if len(item.ProjectIDs) != 1 || item.ProjectIDs[0] != "研发-124" {
			t.Fatalf("第 %d 条语音项目号纠偏失败: %+v", i+1, item)
		}
	}
	records := []SearchRecord{{ID: "n1", Kind: "note", Text: "23 日和测试修复了 124A 充电异常，原因是线材接触不良。", Date: "2026-10-23 10:00:00", Project: "124A"}}
	result, err := client.Search(context.Background(), "一二四A 充电异常是哪天怎么解决的？", records, projects, now)
	if err != nil {
		t.Fatalf("记录搜索失败: %v", err)
	}
	if len(result.Result.RecordIDs) != 1 || result.Result.RecordIDs[0] != "n1" || !strings.Contains(result.Result.Answer, "线材") {
		t.Fatalf("搜索结果不符合预期: %+v", result)
	}
}

func TestAISettingsAndSecretRoundTrip(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("DPAPI 为 Windows 功能")
	}
	dir := useTempDir(t)
	settings := AISettings{BaseURL: "http://localhost:1234/v1", APIPath: "/chat/completions", Model: "local", ContextTokens: 4096}
	data := &StoreData{Version: 1, FilterProjectID: FilterAll, AI: settings}
	if err := saveData(data); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadData()
	if err != nil || loaded.AI != settings {
		t.Fatalf("AI 配置往返不正确: %+v, %v", loaded.AI, err)
	}
	if err := saveAIAPIKey("my-secret"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, ".worklog_ai_key.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "my-secret") {
		t.Fatal("密钥文件包含明文")
	}
	key, err := loadAIAPIKey()
	if err != nil || key != "my-secret" {
		t.Fatalf("密钥往返不正确: %q, %v", key, err)
	}
	if err := saveAIAPIKey(""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".worklog_ai_key.bin")); !os.IsNotExist(err) {
		t.Fatalf("清除密钥后文件仍存在: %v", err)
	}
}

// 25. Gemma 本地模型走 final 通道预填，跳过思考；远端服务不预填
func TestAIGemmaPrefill(t *testing.T) {
	if got := thinkingPrefill(AISettings{BaseURL: "http://127.0.0.1:1234/v1", Model: "google/gemma-4-e2b"}); got != gemmaFinalPrefill {
		t.Fatalf("gemma 预填不正确: %q", got)
	}
	if got := thinkingPrefill(AISettings{BaseURL: "https://api.example.com/v1", Model: "google/gemma-4-e2b"}); got != "" {
		t.Fatalf("远端服务不应预填: %q", got)
	}
}

// 26. 模型预检：名字不在列表里就立刻报错并列出可用项，
//     避免 LM Studio 对不存在的模型挂起不返回（用户看到的“干等”）。
func TestAIEnsureModel(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/models") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"data": []map[string]string{
				{"id": "google/gemma-4-e2b"},
				{"id": "qwen/qwen3.5-9b"},
			},
		})
	}))
	defer server.Close()

	ok, _ := NewAIClient(AISettings{BaseURL: server.URL + "/v1", Model: "google/gemma-4-e2b"}, "")
	if err := ok.EnsureModel(context.Background()); err != nil {
		t.Fatalf("存在的模型不应报错: %v", err)
	}
	bad, _ := NewAIClient(AISettings{BaseURL: server.URL + "/v1", Model: "qwen3.5-9b"}, "")
	err := bad.EnsureModel(context.Background())
	if err == nil || !strings.Contains(err.Error(), "qwen3.5-9b") || !strings.Contains(err.Error(), "google/gemma-4-e2b") {
		t.Fatalf("不存在的模型应报错并列出可用项: %v", err)
	}

	// 列表接口不可用时放行，交给实际请求判断
	notFound := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer notFound.Close()
	nf, _ := NewAIClient(AISettings{BaseURL: notFound.URL + "/v1", Model: "qwen3.5-9b"}, "")
	if err := nf.EnsureModel(context.Background()); err != nil {
		t.Fatalf("列表接口不可用时应放行: %v", err)
	}
}

// 27. ModelsURL 拼接：带 /v1 与不带 /v1 都要正确
func TestAIModelsURL(t *testing.T) {
	s := AISettings{BaseURL: "http://127.0.0.1:1234/v1", APIPath: "/chat/completions"}
	if got, err := s.ModelsURL(); err != nil || got != "http://127.0.0.1:1234/v1/models" {
		t.Fatalf("ModelsURL() = %q, %v", got, err)
	}
	s2 := AISettings{BaseURL: "http://127.0.0.1:1234", APIPath: "/chat/completions"}
	if got, err := s2.ModelsURL(); err != nil || got != "http://127.0.0.1:1234/models" {
		t.Fatalf("无 /v1 时 ModelsURL() = %q, %v", got, err)
	}
}

// 28. 中断：ctx 取消后请求必须很快返回错误，而不是一直挂着
func TestAIChatCancelled(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer func() {
		close(release)
		server.Close()
	}()

	client, err := NewAIClient(AISettings{BaseURL: server.URL + "/v1", Model: "m"}, "")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	if _, err := client.Chat(ctx, []AIChatMessage{{Role: "user", Content: "hi"}}); err == nil {
		t.Fatal("取消后应返回错误")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("取消没有及时生效: %v", elapsed)
	}
}

// 29. 模型输出容错：代码围栏 / 前后解释 / 中文标点 / 单引号 / 裸键名 /
//     尾逗号 / 输出被截断 / 裸数组 / items 是字符串或单个对象 / 数字项目号
func TestParseGenerationTolerance(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want int
		typ  string
		text string
	}{
		{"代码围栏", "```json\n{\"reply\":\"r\",\"items\":[{\"type\":\"note\",\"text\":\"甲\"}]}\n```", 1, "note", "甲"},
		{"前后有解释", "好的，结果如下：{\"reply\":\"r\",\"items\":[{\"type\":\"note\",\"text\":\"甲\"}]} 希望有帮助", 1, "note", "甲"},
		{"中文标点", "{\"reply\":\"r\"，\"items\"：[{\"type\"：\"note\"，\"text\"：\"甲\"}，]}", 1, "note", "甲"},
		{"单引号", `{'reply':'r','items':[{'type':'todo','text':'甲'}]}`, 1, "todo", "甲"},
		{"裸键名", `{reply:"r",items:[{type:note,text:"甲"}]}`, 1, "note", "甲"},
		{"尾逗号", `{"reply":"r","items":[{"type":"note","text":"甲",},],}`, 1, "note", "甲"},
		{"截断", `{"reply":"r","items":[{"type":"note","text":"甲`, 1, "note", "甲"},
		{"裸数组", `[{"type":"todo","text":"甲"}]`, 1, "todo", "甲"},
		{"items是字符串数组", `{"reply":"r","items":["甲","乙"]}`, 2, "", "甲"},
		{"items是单个对象", `{"reply":"r","items":{"type":"todo","text":"甲"}}`, 1, "todo", "甲"},
		{"中文键名", `{"items":[{"类型":"待办","正文":"甲"}]}`, 1, "待办", "甲"},
		{"字符串里有换行", "{\"items\":[{\"type\":\"note\",\"text\":\"第一行\n第二行\"}]}", 1, "note", "第一行\n第二行"},
	}
	for _, c := range cases {
		gen, err := parseGeneration(c.raw)
		if err != nil {
			t.Fatalf("%s：解析失败 %v", c.name, err)
		}
		if len(gen.Items) != c.want {
			t.Fatalf("%s：条数=%d 期望 %d", c.name, len(gen.Items), c.want)
		}
		if c.typ != "" && gen.Items[0].Type != c.typ {
			t.Fatalf("%s：type=%q 期望 %q", c.name, gen.Items[0].Type, c.typ)
		}
		if c.text != "" && gen.Items[0].Text != c.text {
			t.Fatalf("%s：text=%q 期望 %q", c.name, gen.Items[0].Text, c.text)
		}
	}
}

// 30. 重复字段取第一次：小模型常在结尾复写空值，会把正确内容覆盖掉
func TestParseGenerationDuplicateKeys(t *testing.T) {
	raw := `{"reply":"r","items":[{"type":"todo","text":"甲","projectIds":["研发-124"],"projectIds":[],"dueDate":"2026-12-01","dueDate":""}]}`
	gen, err := parseGeneration(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(gen.Items) != 1 {
		t.Fatalf("条数=%d", len(gen.Items))
	}
	it := gen.Items[0]
	if len(it.ProjectIDs) != 1 || it.ProjectIDs[0] != "研发-124" {
		t.Fatalf("projectIds 取了后一个空值：%v", it.ProjectIDs)
	}
	if it.DueDate != "2026-12-01" {
		t.Fatalf("dueDate 取了后一个空值：%q", it.DueDate)
	}
}

// 31. 项目号写成数字也要认（模型常输出 projectIds:[124]）
func TestParseGenerationNumberProjectID(t *testing.T) {
	gen, err := parseGeneration(`{"items":[{"type":"note","text":"甲","projectIds":[124]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if got := gen.Items[0].ProjectIDs; len(got) != 1 || got[0] != "124" {
		t.Fatalf("数字项目号没接住：%v", got)
	}
}

// 32. 归一化规则：待办未来日期补截止时间、00:00 视作未指定、正文回填项目号
func TestNormalizeAIDraft(t *testing.T) {
	now := time.Date(2026, 11, 28, 10, 0, 0, 0, time.Local)
	projects := []AIProjectOption{
		{ID: "研发-124", Name: "124", Category: "研发"},
		{ID: "产品-P01", Name: "P01", Category: "产品"},
	}

	// 只写了 date/time 的待办 → 未来日期补成截止时间
	d := AIDraft{Type: "todo", Text: "继续调试", Date: "2026-11-29", Time: "15:00:00"}
	normalizeAIDraft(&d, projects, now)
	if d.DueDate != "2026-11-29" || d.DueTime != "15:00:00" {
		t.Fatalf("待办未来日期没补截止：%q %q", d.DueDate, d.DueTime)
	}

	// 00:00:00 视为没说具体时间 → 17:00
	d = AIDraft{Type: "todo", Text: "交报告", DueDate: "2026-12-01", DueTime: "00:00:00"}
	normalizeAIDraft(&d, projects, now)
	if d.DueTime != "17:00:00" {
		t.Fatalf("00:00 没转成 17:00：%q", d.DueTime)
	}

	// 记事不补截止时间
	d = AIDraft{Type: "note", Text: "完成装配", Date: "2026-11-29", Time: "09:00:00"}
	normalizeAIDraft(&d, projects, now)
	if d.DueDate != "" || d.DueTime != "" {
		t.Fatalf("记事不该有截止时间：%q %q", d.DueDate, d.DueTime)
	}

	// 项目号为空时从正文回填（唯一匹配）
	d = AIDraft{Type: "note", Text: "124项目的装配已完成"}
	normalizeAIDraft(&d, projects, now)
	if len(d.ProjectIDs) != 1 || d.ProjectIDs[0] != "研发-124" {
		t.Fatalf("正文回填项目号失败：%v", d.ProjectIDs)
	}

	// 正文没提项目就不该乱挂
	d = AIDraft{Type: "note", Text: "今天开了个会"}
	normalizeAIDraft(&d, projects, now)
	if len(d.ProjectIDs) != 0 {
		t.Fatalf("不该乱挂项目：%v", d.ProjectIDs)
	}
}

// 33. 项目清单按预算裁剪：列表太长时只给相关候选，避免顶爆小模型上下文
func TestCandidateProjects(t *testing.T) {
	var many []AIProjectOption
	for i := 0; i < 40; i++ {
		many = append(many, AIProjectOption{ID: fmt.Sprintf("研发-P%02d", i), Name: fmt.Sprintf("P%02d", i), Category: "研发"})
	}
	cands, ok := candidateProjects("把P07的图纸发给客户", many, 8)
	if !ok || len(cands) != 1 || cands[0].ID != "研发-P07" {
		t.Fatalf("候选筛选不对：ok=%v %v", ok, cands)
	}
	if cands, ok := candidateProjects("今天开了个会", many, 8); ok || len(cands) != 0 {
		t.Fatalf("无命中时应不给清单：ok=%v %v", ok, cands)
	}
	// 短清单全给
	few := []AIProjectOption{{ID: "研发-124", Name: "124"}, {ID: "产品-P01", Name: "P01"}}
	if cands, ok := candidateProjects("随便", few, 8); !ok || len(cands) != 2 {
		t.Fatalf("短清单应全给：ok=%v %v", ok, cands)
	}
}

// 34. 生成提示词必须包含格式约束、日期参照与字段说明
func TestBuildGeneratePrompt(t *testing.T) {
	now := time.Date(2026, 11, 28, 10, 0, 0, 0, time.Local)
	p := buildGeneratePrompt("明天下午3点前把P01的图纸发给客户", []AIProjectOption{{ID: "产品-P01", Name: "P01"}}, now)
	for _, want := range []string{`"items"`, `"dueDate"`, "只输出一个 JSON 对象", "2026-11-29", "下周一=2026-11-30", "产品-P01"} {
		if !strings.Contains(p, want) {
			t.Fatalf("提示词缺少 %q", want)
		}
	}
	tiny := buildGeneratePromptTiny(now)
	if !strings.Contains(tiny, `"items"`) || len([]rune(tiny)) > 600 {
		t.Fatalf("极简提示词不合格（长度 %d）", len([]rune(tiny)))
	}
}

// 35. 上下文超限错误要能识别并给出可操作提示
func TestContextLengthError(t *testing.T) {
	err := friendlyAIHTTPError(400, []byte(`{"error":"The number of tokens to keep from the initial prompt is greater than the context length (n_keep: 1893>= n_ctx: 1792)"}`))
	if err == nil || !strings.Contains(err.Error(), "Context Length") {
		t.Fatalf("上下文超限提示不合格：%v", err)
	}
	if !isContextLengthError(err) {
		t.Fatal("isContextLengthError 没识别出上下文超限")
	}
	if isContextLengthError(nil) || isContextLengthError(fmt.Errorf("别的错误")) {
		t.Fatal("非上下文错误被误判")
	}
}

// 36. 两段式检索：按 AI 给的范围取数（项目 / 时间段 / 关键词 / 类型），并受预算限制
func TestGatherSearchRecords(t *testing.T) {
	records := []SearchRecord{
		{ID: "a", Kind: TypeNote, Text: "装配完成", Date: "2026-10-19 10:00:00", Project: "124"},
		{ID: "b", Kind: TypeTodo, Text: "继续调试", Date: "2026-10-25 10:00:00", Project: "124"},
		{ID: "c", Kind: TypeNote, Text: "装配会议", Date: "2026-09-01 10:00:00", Project: "124"},
		{ID: "d", Kind: TypeNote, Text: "装配完成", Date: "2026-10-20 10:00:00", Project: "P01"},
	}
	projects := []AIProjectOption{
		{ID: "研发-124", Name: "124", Category: "研发"},
		{ID: "产品-P01", Name: "P01", Category: "产品"},
	}
	// 项目 + 时间段 + 关键词
	plan := AISearchPlan{Requests: []AISearchRequest{{
		ProjectIDs: []string{"研发-124"}, Keywords: []string{"装配"},
		DateFrom: "2026-10-01", DateTo: "2026-10-31",
	}}}
	picked, desc := gatherSearchRecords(records, plan, "124 装配", projects, 2000)
	if len(picked) != 1 || picked[0].ID != "a" {
		t.Fatalf("范围取数不正确: %+v", picked)
	}
	if len(desc) != 1 || !strings.Contains(desc[0], "项目 124") || !strings.Contains(desc[0], "装配") {
		t.Fatalf("取数描述不正确: %v", desc)
	}

	// 只给项目：该项目的全部记录，按日期倒序
	plan = AISearchPlan{Requests: []AISearchRequest{{ProjectIDs: []string{"研发-124"}}}}
	picked, _ = gatherSearchRecords(records, plan, "", projects, 2000)
	if len(picked) != 3 || picked[0].ID != "b" || picked[2].ID != "c" {
		t.Fatalf("按项目取数不正确: %+v", picked)
	}

	// 只给类型
	plan = AISearchPlan{Requests: []AISearchRequest{{Kinds: []string{"todo"}}}}
	picked, _ = gatherSearchRecords(records, plan, "", projects, 2000)
	if len(picked) != 1 || picked[0].ID != "b" {
		t.Fatalf("按类型取数不正确: %+v", picked)
	}

	// 预算很小：只取第一条
	plan = AISearchPlan{Requests: []AISearchRequest{{ProjectIDs: []string{"研发-124"}}}}
	picked, _ = gatherSearchRecords(records, plan, "", projects, 40)
	if len(picked) != 1 {
		t.Fatalf("预算限制没生效: %+v", picked)
	}

	// 空计划 → 退回关键词检索
	picked, desc = gatherSearchRecords(records, AISearchPlan{Keywords: []string{"装配"}}, "装配", projects, 2000)
	if len(picked) == 0 || !strings.Contains(desc[0], "关键词") {
		t.Fatalf("空计划兜底不正确: %+v / %v", picked, desc)
	}
}

// 37. 两段式检索流程：第一段要数据、第二段回答；记录不下发超预算的部分
func TestSearchTwoPhase(t *testing.T) {
	var calls int
	var secondUserMsg string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req aiChatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		calls++
		if calls == 1 {
			for _, want := range []string{"requests", "projectIds", "dateFrom", "今天=", "研发-124", "一二四A"} {
				if !strings.Contains(req.Messages[0].Content, want) {
					t.Errorf("规划提示词缺少 %q", want)
					return
				}
			}
			writeAIResponse(t, w, `{"requests":[{"projectIds":["研发-124"],"keywords":["装配"],"dateFrom":"2026-10-01","dateTo":"2026-10-31"}]}`)
			return
		}
		secondUserMsg = req.Messages[1].Content
		writeAIResponse(t, w, `{"answer":"10 月 19 日完成装配。","recordIds":["n1"]}`)
	}))
	defer server.Close()

	client, _ := NewAIClient(AISettings{BaseURL: server.URL, APIPath: "/chat/completions", Model: "m", ContextTokens: 1200}, "")
	records := []SearchRecord{
		{ID: "n1", Kind: TypeNote, Text: "装配完成", Date: "2026-10-19 10:00:00", Project: "124"},
		{ID: "n2", Kind: TypeNote, Text: "装配完成", Date: "2026-11-20 10:00:00", Project: "124"},
		{ID: "n3", Kind: TypeNote, Text: "采购显示器", Date: "2026-10-20 10:00:00", Project: "P01"},
	}
	// 记录数超过快速路径阈值，走两段式
	many := append([]SearchRecord{}, records...)
	for i := 0; i < 20; i++ {
		many = append(many, SearchRecord{ID: fmt.Sprintf("x%d", i), Kind: TypeNote, Text: "无关记录", Date: "2026-08-01 09:00:00", Project: "T01"})
	}
	projects := []AIProjectOption{{ID: "研发-124", Name: "124", Category: "研发", Aliases: []string{"一二四A"}}}
	result, err := client.Search(context.Background(), "124 十月的装配情况", many, projects, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("应调用两次模型（规划+回答），实际 %d", calls)
	}
	if len(result.Result.RecordIDs) != 1 || result.Result.RecordIDs[0] != "n1" {
		t.Fatalf("回答来源不正确: %+v", result.Result)
	}
	// 只应把 10 月 + 124 + 装配 的那条交给模型
	if strings.Contains(secondUserMsg, "n2") || strings.Contains(secondUserMsg, "n3") {
		t.Fatalf("超出 AI 请求范围的记录被下发了: %s", secondUserMsg)
	}
	if !strings.Contains(secondUserMsg, "#n1") {
		t.Fatalf("目标记录没有下发: %s", secondUserMsg)
	}
	if len(result.Requests) != 1 || !strings.Contains(result.Requests[0], "项目 124") {
		t.Fatalf("取数说明不正确: %v", result.Requests)
	}
	if result.Budget != 660 { // 1200 * 55%
		t.Fatalf("预算计算不正确: %d", result.Budget)
	}
}

// 38. 上下文长度设置：默认与边界钳制
func TestAIContextTokensNormalize(t *testing.T) {
	if got := normalizeAISettings(AISettings{}).ContextTokens; got != defaultAIContextTokens {
		t.Fatalf("默认上下文不正确: %d", got)
	}
	if got := normalizeAISettings(AISettings{ContextTokens: 100}).ContextTokens; got != minAIContextTokens {
		t.Fatalf("下限钳制不正确: %d", got)
	}
	if got := normalizeAISettings(AISettings{ContextTokens: 9999999}).ContextTokens; got != maxAIContextTokens {
		t.Fatalf("上限钳制不正确: %d", got)
	}
	if got := searchRecordBudget(AISettings{ContextTokens: 4096}); got != 2252 {
		t.Fatalf("记录预算不正确: %d", got)
	}
}

// 39. 快速路径：记录很少时只调一次模型，不额外跑规划
func TestSearchFastPath(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		writeAIResponse(t, w, `{"answer":"只有一条记录。","recordIds":["n1"]}`)
	}))
	defer server.Close()
	client, _ := NewAIClient(AISettings{BaseURL: server.URL, APIPath: "/chat/completions", Model: "m"}, "")
	records := []SearchRecord{{ID: "n1", Kind: TypeNote, Text: "装配完成", Date: "2026-10-19 10:00:00", Project: "124"}}
	result, err := client.Search(context.Background(), "装配", records, nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || result.SentCount != 1 || len(result.Requests) != 1 {
		t.Fatalf("快速路径不正确: calls=%d %+v", calls, result)
	}
}

// 40. 本地日期识别：模型没给日期时按问句兜底
func TestInferDateRange(t *testing.T) {
	now := time.Date(2026, 11, 28, 15, 0, 0, 0, time.Local) // 周六
	cases := []struct{ q, from, to string }{
		{"124今天干了什么", "2026-11-28", "2026-11-28"},
		{"昨天做了什么", "2026-11-27", "2026-11-27"},
		{"本周的进展", "2026-11-23", "2026-11-28"},
		{"上周做了什么", "2026-11-16", "2026-11-22"},
		{"上个月124的装配进展", "2026-10-01", "2026-10-31"},
		{"10月1日到10月15日都记了什么", "2026-10-01", "2026-10-15"},
		{"最近的记录", "", ""},
	}
	for _, c := range cases {
		from, to := inferDateRange(c.q, now)
		if from != c.from || to != c.to {
			t.Fatalf("%q → %q~%q，期望 %q~%q", c.q, from, to, c.from, c.to)
		}
	}
}

// 41. 规划日期纠偏：模型把“上个月”写成 2025 年时要能改回来
func TestFixPlanDates(t *testing.T) {
	now := time.Date(2026, 11, 28, 15, 0, 0, 0, time.Local)
	records := []SearchRecord{{ID: "n1", Date: "2026-10-19 10:00:00"}, {ID: "n2", Date: "2026-11-28 10:00:00"}}
	plan := AISearchPlan{Requests: []AISearchRequest{{DateFrom: "2025-10-01", DateTo: "2025-10-31"}}}
	got := fixPlanDates(plan, records, now)
	if got.Requests[0].DateFrom != "2026-10-01" || got.Requests[0].DateTo != "2026-10-31" {
		t.Fatalf("年份纠偏失败: %+v", got.Requests[0])
	}
	// 完全无关的日期清空，避免把范围过滤成空
	plan = AISearchPlan{Requests: []AISearchRequest{{DateFrom: "2020-01-01", DateTo: "2020-01-31"}}}
	got = fixPlanDates(plan, records, now)
	if got.Requests[0].DateFrom != "" || got.Requests[0].DateTo != "" {
		t.Fatalf("越界日期未清空: %+v", got.Requests[0])
	}
}

// 42. 规划补齐：问句里的项目号/日期补进空缺字段
func TestEnrichPlan(t *testing.T) {
	now := time.Date(2026, 11, 28, 15, 0, 0, 0, time.Local)
	projects := []AIProjectOption{{ID: "研发-124", Name: "124", Category: "研发"}}
	plan := enrichPlan(AISearchPlan{}, "124上个月都有哪些进展", projects, now)
	if len(plan.Requests) != 1 {
		t.Fatalf("应补出一条请求: %+v", plan)
	}
	req := plan.Requests[0]
	if len(req.ProjectIDs) != 1 || req.ProjectIDs[0] != "研发-124" {
		t.Fatalf("项目未补齐: %+v", req)
	}
	if req.DateFrom != "2026-10-01" || req.DateTo != "2026-10-31" {
		t.Fatalf("日期未补齐: %+v", req)
	}
	// 模型已给的项目不要覆盖
	plan = AISearchPlan{Requests: []AISearchRequest{{ProjectIDs: []string{"产品-P01"}}}}
	got := enrichPlan(plan, "124 的情况", []AIProjectOption{{ID: "研发-124", Name: "124"}, {ID: "产品-P01", Name: "P01"}}, now)
	if got.Requests[0].ProjectIDs[0] != "产品-P01" {
		t.Fatalf("已有项目被覆盖: %+v", got.Requests[0])
	}
}

// 43. 命中为空时的逐级放宽：关键词过窄就丢掉关键词，保留项目/日期
func TestGatherSearchRecordsRelax(t *testing.T) {
	records := []SearchRecord{
		{ID: "a", Kind: TypeNote, Text: "整理设计文档", Date: "2026-10-19 10:00:00", Project: "124"},
		{ID: "b", Kind: TypeNote, Text: "装配完成", Date: "2026-11-28 10:00:00", Project: "124"},
	}
	projects := []AIProjectOption{{ID: "研发-124", Name: "124", Category: "研发"}}
	plan := AISearchPlan{Requests: []AISearchRequest{{
		ProjectIDs: []string{"研发-124"}, Keywords: []string{"装配"},
		DateFrom: "2026-10-01", DateTo: "2026-10-31",
	}}}
	picked, desc := gatherSearchRecords(records, plan, "124 上个月装配进展", projects, 2000)
	if len(picked) != 1 || picked[0].ID != "a" {
		t.Fatalf("放宽关键词后应命中 10 月的记录: %+v", picked)
	}
	if !strings.Contains(desc[0], "放宽关键词") {
		t.Fatalf("描述未标注放宽: %v", desc)
	}
}

// 44. 上下文长度填 0 = 不限制：预算放开、发送前不再拦截
func TestAIContextUnlimitedSkipsBudget(t *testing.T) {
	s := normalizeAISettings(AISettings{ContextTokens: 4096, ContextUnlimited: true})
	if !s.ContextUnlimited || s.ContextTokens != 0 {
		t.Fatalf("不限制设置应保留标记并清空长度: %+v", s)
	}
	if got := aiBudgetChars(s); got != aiNoBudget {
		t.Fatalf("不限制时预算应为哨兵值: %d", got)
	}
	if got := searchRecordBudget(s); got != aiNoBudget {
		t.Fatalf("不限制时搜索记录未放开: %d", got)
	}
	if got := summaryRecordBudget(s); got != aiNoBudget {
		t.Fatalf("不限制时总结记录未放开: %d", got)
	}
	if got := aiBudgetForReport(s, searchRecordBudget(s)); got != 0 {
		t.Fatalf("不限制时界面不应显示预算数字: %d", got)
	}
	// 严格预算模式下，超长输入也照常发送
	var streamFlag bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var got aiChatRequest
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		streamFlag = got.Stream
		writeAIResponse(t, w, "好的")
	}))
	defer server.Close()
	client, err := NewAIClient(AISettings{BaseURL: server.URL, APIPath: "/chat/completions", Model: "m", ContextUnlimited: true}, "")
	if err != nil {
		t.Fatal(err)
	}
	reply, err := client.WithStrictInputBudget().Chat(context.Background(), []AIChatMessage{{Role: "user", Content: strings.Repeat("甲", 50000)}})
	if err != nil || reply != "好的" {
		t.Fatalf("不限制时不应拦截长输入: reply=%q err=%v", reply, err)
	}
	if streamFlag {
		t.Fatal("普通 Chat 不应请求流式")
	}
	// 没有勾选不限制时，填 0 仍按默认长度处理
	if got := normalizeAISettings(AISettings{ContextTokens: 0}).ContextTokens; got != defaultAIContextTokens {
		t.Fatalf("填 0 且未选择不限制应回到默认值: %d", got)
	}
}

// 45. 流式对话：按 SSE 增量回调累计正文，最终返回完整答案
func TestAIChatStreamDeliversPartials(t *testing.T) {
	var gotStream bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var got aiChatRequest
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		gotStream = got.Stream
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, ": ping\n\n") // 心跳注释行必须被忽略
		for _, piece := range []string{"今天", "完成", "装配", "。"} {
			chunk, _ := json.Marshal(map[string]interface{}{
				"choices": []map[string]interface{}{{"delta": map[string]interface{}{"content": piece}}},
			})
			fmt.Fprintf(w, "data: %s\n\n", chunk)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()
	client, err := NewAIClient(AISettings{BaseURL: server.URL, APIPath: "/chat/completions", Model: "m"}, "")
	if err != nil {
		t.Fatal(err)
	}
	var partials []string
	reply, err := client.ChatStream(context.Background(), []AIChatMessage{{Role: "user", Content: "总结一下"}}, func(text string) {
		partials = append(partials, text)
	})
	if err != nil {
		t.Fatal(err)
	}
	if !gotStream {
		t.Fatal("ChatStream 应带 stream=true")
	}
	if reply != "今天完成装配。" {
		t.Fatalf("流式拼接不正确: %q", reply)
	}
	if len(partials) == 0 || partials[len(partials)-1] != reply {
		t.Fatalf("最后一次回调应是完整正文: %v", partials)
	}
	for i := 1; i < len(partials); i++ {
		if len(partials[i]) < len(partials[i-1]) || !strings.HasPrefix(reply, partials[i]) {
			t.Fatalf("中间增量必须是递增前缀: %v", partials)
		}
	}
}

// 46. 流式的两种退化：服务忽略 stream 直接回整包 JSON；流里带 error 负载
func TestAIChatStreamFallbackAndError(t *testing.T) {
	jsonServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeAIResponse(t, w, "整包回答")
	}))
	defer jsonServer.Close()
	client, err := NewAIClient(AISettings{BaseURL: jsonServer.URL, APIPath: "/chat/completions", Model: "m"}, "")
	if err != nil {
		t.Fatal(err)
	}
	seen := ""
	reply, err := client.ChatStream(context.Background(), []AIChatMessage{{Role: "user", Content: "hi"}}, func(text string) { seen = text })
	if err != nil || reply != "整包回答" || seen != "整包回答" {
		t.Fatalf("服务不支持流式时应退回整包解析: reply=%q seen=%q err=%v", reply, seen, err)
	}

	errServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "data: {\"error\":{\"message\":\"模型显存不足\"}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer errServer.Close()
	client2, err := NewAIClient(AISettings{BaseURL: errServer.URL, APIPath: "/chat/completions", Model: "m"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client2.ChatStream(context.Background(), []AIChatMessage{{Role: "user", Content: "hi"}}, func(string) {}); err == nil || !strings.Contains(err.Error(), "模型显存不足") {
		t.Fatalf("流内 error 应报出来: %v", err)
	}
}
