package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSummaryPeriodRange(t *testing.T) {
	loc := time.Local
	cases := []struct {
		name, period string
		now          time.Time
		from, to     string
		label        string
	}{
		{"今日", AISummaryDay, time.Date(2026, 11, 29, 15, 4, 0, 0, loc), "2026-11-29", "2026-11-29", "今日总结"},
		{"周日所属周", AISummaryWeek, time.Date(2026, 11, 29, 15, 4, 0, 0, loc), "2026-11-23", "2026-11-29", "本周总结"},
		{"周三所属周", AISummaryWeek, time.Date(2026, 11, 25, 15, 4, 0, 0, loc), "2026-11-23", "2026-11-25", "本周总结"},
		{"跨年周", AISummaryWeek, time.Date(2027, 1, 1, 15, 4, 0, 0, loc), "2026-12-28", "2027-01-01", "本周总结"},
		{"本月", AISummaryMonth, time.Date(2026, 11, 29, 15, 4, 0, 0, loc), "2026-11-01", "2026-11-29", "本月总结"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			from, to, label, err := summaryPeriodRange(tc.period, tc.now)
			if err != nil {
				t.Fatal(err)
			}
			if from.Format("2006-01-02") != tc.from || to.Format("2006-01-02") != tc.to || label != tc.label {
				t.Fatalf("范围不正确：%s %s %s", from.Format("2006-01-02"), to.Format("2006-01-02"), label)
			}
		})
	}
	if _, _, _, err := summaryPeriodRange("year", time.Now()); err == nil {
		t.Fatal("不支持的周期应报错")
	}
}

func TestFilterSearchRecordsByDate(t *testing.T) {
	from := time.Date(2026, 11, 23, 0, 0, 0, 0, time.Local)
	to := time.Date(2026, 11, 29, 0, 0, 0, 0, time.Local)
	records := []SearchRecord{
		{ID: "future", Date: "2026-11-30 08:00:00"},
		{ID: "old", Date: "2026-11-22 23:59:59"},
		{ID: "end", Date: "2026-11-29 23:59:59"},
		{ID: "start", Date: "2026-11-23 00:00:00"},
	}
	got := filterSearchRecordsByDate(records, from, to)
	if len(got) != 2 || got[0].ID != "start" || got[1].ID != "end" {
		t.Fatalf("日期边界筛选不正确：%+v", got)
	}
}

func TestPackSummaryRecordsPrefersRecentWithinBudget(t *testing.T) {
	records := []SearchRecord{
		{ID: "old", Date: "2026-11-23 09:00:00", Text: "旧记录"},
		{ID: "middle", Date: "2026-11-25 09:00:00", Text: "中间记录"},
		{ID: "new", Date: "2026-11-29 09:00:00", Text: "新记录"},
	}
	cost := 0
	for _, record := range records {
		if n := len([]rune(formatSearchRecordLine(record, 220))) + 1; n > cost {
			cost = n
		}
	}
	got := packSummaryRecords(records, cost*2)
	if len(got) != 2 || got[0].ID != "middle" || got[1].ID != "new" {
		t.Fatalf("应优先保留最近两条并恢复时间顺序：%+v", got)
	}

	// 最新一条单独超预算时，跳过它，仍总结能放下的旧记录。
	long := records[2]
	long.ID = strings.Repeat("x", 500)
	got = packSummaryRecords([]SearchRecord{long, records[0], records[1]}, cost*2)
	if len(got) != 2 || got[0].ID != "old" || got[1].ID != "middle" {
		t.Fatalf("超长单条不应阻止其他记录：%+v", got)
	}
}

func TestAISummarizeBuildsPeriodRequest(t *testing.T) {
	now := time.Date(2026, 11, 29, 15, 4, 0, 0, time.Local)
	records := []SearchRecord{
		{ID: "outside", Kind: TypeNote, Date: "2026-11-22 09:00:00", Project: "研发", Text: "上周记录不应进入本周"},
		{ID: "monday", Kind: TypeNote, Date: "2026-11-23 09:00:00", Project: "研发", Text: "完成充电异常定位"},
		{ID: "sunday", Kind: TypeTodo, Date: "2026-11-29 18:00:00", Project: "测试", Text: "待办：提交复测报告"},
	}
	var got aiChatRequest
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		writeAIResponse(t, w, "```text\n一、总体概况\n完成问题定位。\n```")
	}))
	defer server.Close()
	client, err := NewAIClient(AISettings{BaseURL: server.URL, APIPath: "/chat/completions", Model: "m", ContextTokens: 4096}, "")
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.WithStrictInputBudget().Summarize(context.Background(), AISummaryWeek, records, now)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Total != 2 || resp.SentCount != 2 || resp.Truncated || resp.From != "2026-11-23" || resp.To != "2026-11-29" {
		t.Fatalf("总结范围/计数不正确：%+v", resp)
	}
	if !strings.HasPrefix(resp.Answer, "一、总体概况") || strings.Contains(resp.Answer, "```") {
		t.Fatalf("总结正文清理不正确：%q", resp.Answer)
	}
	if len(got.Messages) != 2 || got.Messages[0].Role != "system" || got.Messages[1].Role != "user" {
		t.Fatalf("总结应使用系统+用户两条消息：%+v", got.Messages)
	}
	for _, want := range []string{"本周总结", "2026-11-23", "2026-11-29", aiFastInstruction} {
		if !strings.Contains(got.Messages[0].Content, want) {
			t.Fatalf("总结系统提示缺少 %q：%s", want, got.Messages[0].Content)
		}
	}
	for _, want := range []string{"monday", "sunday", "完成充电异常定位", "提交复测报告"} {
		if !strings.Contains(got.Messages[1].Content, want) {
			t.Fatalf("总结用户消息缺少 %q：%s", want, got.Messages[1].Content)
		}
	}
	if strings.Contains(got.Messages[1].Content, "outside") || atomic.LoadInt32(&calls) != 1 {
		t.Fatalf("范围外记录不应发送，请求次数=%d", calls)
	}
}

func TestAISummarizeTruncationIsExplicit(t *testing.T) {
	now := time.Date(2026, 11, 29, 15, 4, 0, 0, time.Local)
	records := []SearchRecord{
		{ID: "old" + strings.Repeat("x", 420), Date: "2026-11-23 09:00:00", Text: strings.Repeat("旧", 100)},
		{ID: "new" + strings.Repeat("x", 420), Date: "2026-11-29 09:00:00", Text: strings.Repeat("新", 100)},
	}
	var system string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var got aiChatRequest
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		system = got.Messages[0].Content
		writeAIResponse(t, w, "仅基于最近记录总结。")
	}))
	defer server.Close()
	client, _ := NewAIClient(AISettings{BaseURL: server.URL, APIPath: "/chat/completions", Model: "m", ContextTokens: 1792}, "")
	resp, err := client.WithStrictInputBudget().Summarize(context.Background(), AISummaryWeek, records, now)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Total != 2 || resp.SentCount != 1 || !resp.Truncated || len(resp.RecordIDs) != 1 || !strings.HasPrefix(resp.RecordIDs[0], "new") {
		t.Fatalf("截断信息不正确：%+v", resp)
	}
	if !strings.Contains(system, "不得声称覆盖全部") || !strings.Contains(system, "1 条") {
		t.Fatalf("模型未被明确告知只覆盖部分记录：%s", system)
	}
}

func TestAISummarizeNoRecordsDoesNotRequestModel(t *testing.T) {
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		writeAIResponse(t, w, "不应到达")
	}))
	defer server.Close()
	client, _ := NewAIClient(AISettings{BaseURL: server.URL, APIPath: "/chat/completions", Model: "m"}, "")
	now := time.Date(2026, 11, 29, 15, 4, 0, 0, time.Local)
	resp, err := client.Summarize(context.Background(), AISummaryDay, []SearchRecord{{ID: "old", Date: "2026-11-28 09:00:00"}}, now)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Total != 0 || !strings.Contains(resp.Answer, "没有可总结") || atomic.LoadInt32(&calls) != 0 {
		t.Fatalf("空记录应直接返回且不请求模型：resp=%+v calls=%d", resp, calls)
	}
}

func TestAISummarizeOverBudgetDoesNotRequestModel(t *testing.T) {
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		writeAIResponse(t, w, "不应到达")
	}))
	defer server.Close()
	client, _ := NewAIClient(AISettings{BaseURL: server.URL, APIPath: "/chat/completions", Model: "m", ContextTokens: 512}, "")
	now := time.Date(2026, 11, 29, 15, 4, 0, 0, time.Local)
	record := SearchRecord{ID: strings.Repeat("x", 600), Date: "2026-11-29 09:00:00", Text: "记录"}
	_, err := client.WithStrictInputBudget().Summarize(context.Background(), AISummaryDay, []SearchRecord{record}, now)
	if err == nil || !strings.Contains(err.Error(), "未发送") || atomic.LoadInt32(&calls) != 0 {
		t.Fatalf("总结超预算应提示且不请求模型：err=%v calls=%d", err, calls)
	}
}

func TestBuildSearchRecordsUsesActivityDateAndAllProjects(t *testing.T) {
	orig := app
	t.Cleanup(func() { app = orig })
	now := time.Date(2026, 11, 29, 15, 4, 0, 0, time.Local)
	old := now.AddDate(-1, 0, 0)
	d := testStore(t)
	d.ProjectAliases = map[string][]string{"分类-项目B": {"乙项目"}}
	app = &appState{
		data: d,
		items: map[string][]Item{
			"分类-项目A": {
				{ID: "note", Type: TypeNote, Text: "本周记事", Time: now, ProjectIDs: []string{"分类-项目A", "分类-项目B"}},
				{ID: "done", Type: TypeTodo, Text: "本周完成", Done: true, Time: old, DoneTime: now, ProjectID: "分类-项目A"},
			},
		},
		probs: []Problem{{
			ID: "分类-项目A-问题", Name: "问题", Time: old, ProjectID: "分类-项目A",
			Log: []ProblemEntry{{ID: "log", Text: "本周新增处理纪实", Time: now}},
		}},
	}
	records := buildSearchRecords()
	if len(records) != 3 {
		t.Fatalf("记录数不正确：%+v", records)
	}
	byID := make(map[string]SearchRecord, len(records))
	for _, record := range records {
		byID[record.ID] = record
	}
	for _, id := range []string{"note", "done", "分类-项目A-问题"} {
		if !strings.HasPrefix(byID[id].Date, "2026-11-29") {
			t.Fatalf("%s 应按本周活动时间进入总结：%+v", id, byID[id])
		}
	}
	for _, want := range []string{"项目A", "项目B", "乙项目"} {
		if !strings.Contains(byID["note"].Project, want) {
			t.Fatalf("多项目记录应发送全部项目名和别名，缺少 %q：%q", want, byID["note"].Project)
		}
	}
}

func TestLiveLMStudioSummary(t *testing.T) {
	if os.Getenv("WORKLOG_LIVE_LMSTUDIO") != "1" {
		t.Skip("设置 WORKLOG_LIVE_LMSTUDIO=1 后运行本地 LM Studio 周期总结集成测试")
	}
	client, err := NewAIClient(AISettings{
		BaseURL: os.Getenv("WORKLOG_LIVE_AI_BASE_URL"),
		APIPath: "/chat/completions",
		Model:   os.Getenv("WORKLOG_LIVE_AI_MODEL"),
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	today := now.Format("2006-01-02") + " 10:00:00"
	records := []SearchRecord{
		{ID: "live-note", Kind: TypeNote, Date: today, Project: "研发", Text: "124A 充电异常已定位为线材接触不良，更换线材后复测通过。"},
		{ID: "live-todo", Kind: TypeTodo, Date: today, Project: "测试", Text: "待办：明天前提交 124A 复测报告。"},
		{ID: "live-problem", Kind: "problem", Date: today, Project: "研发", Text: "问题：124A 充电异常。已更换线材，等待测试提交报告。"},
	}
	ctx, cancel := context.WithTimeout(context.Background(), aiRequestTimeout)
	defer cancel()
	client = client.WithStrictInputBudget()
	if err := client.EnsureModel(ctx); err != nil {
		t.Fatal(err)
	}
	resp, err := client.Summarize(ctx, AISummaryDay, records, now)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Total != 3 || resp.SentCount == 0 || strings.TrimSpace(resp.Answer) == "" {
		t.Fatalf("真实模型未返回有效总结：%+v", resp)
	}
	if !strings.Contains(resp.Answer, "124A") {
		t.Fatalf("总结应保留关键项目号：%s", resp.Answer)
	}
	t.Logf("模型=%s，总结=%s", client.settings.Model, resp.Answer)
}

func TestBuildAISummaryNote(t *testing.T) {
	if got := buildAISummaryNote(nil); got != "" {
		t.Fatalf("空总结不应生成记事：%q", got)
	}
	got := buildAISummaryNote(&AISummaryResponse{
		Label: "本周总结", From: "2026-11-23", To: "2026-11-29", Answer: "一、总体概况\n完成定位。",
	})
	if got != "本周总结（2026-11-23 至 2026-11-29）\n\n一、总体概况\n完成定位。" {
		t.Fatalf("总结记事格式不正确：%q", got)
	}
}
