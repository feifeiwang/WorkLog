package main

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
)

const (
	AISummaryDay   = "day"
	AISummaryWeek  = "week"
	AISummaryMonth = "month"
)

// AISummaryResponse 是一次周期总结的结果。Total 是时间段内的全部记录数，
// SentCount 是实际发给模型的记录数；上下文装不下时 Truncated 为 true。
type AISummaryResponse struct {
	Period    string
	Label     string
	From      string
	To        string
	Answer    string
	Total     int
	SentCount int
	Budget    int
	Truncated bool
	RecordIDs []string
}

// summaryPeriodRange 按本地时间计算总结范围。本周从周一开始，月从 1 日开始，
// 结束日统一为今天，避免把未来日期算进总结。
func summaryPeriodRange(period string, now time.Time) (time.Time, time.Time, string, error) {
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local)
	switch period {
	case AISummaryDay:
		return today, today, "今日总结", nil
	case AISummaryWeek:
		from := today.AddDate(0, 0, -isoWeekday(now)+1)
		return from, today, "本周总结", nil
	case AISummaryMonth:
		from := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.Local)
		return from, today, "本月总结", nil
	default:
		return time.Time{}, time.Time{}, "", fmt.Errorf("不支持的总结周期")
	}
}

// filterSearchRecordsByDate 使用记录日期前缀做包含边界的本地日期筛选。
func filterSearchRecordsByDate(records []SearchRecord, from, to time.Time) []SearchRecord {
	fromStr, toStr := from.Format("2006-01-02"), to.Format("2006-01-02")
	out := make([]SearchRecord, 0, len(records))
	for _, r := range records {
		day := r.Date
		if len(day) > 10 {
			day = day[:10]
		}
		if day >= fromStr && day <= toStr {
			out = append(out, r)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Date == out[j].Date {
			return out[i].ID < out[j].ID
		}
		return out[i].Date < out[j].Date
	})
	return out
}

// summaryRecordBudget 给记录正文留出约 60% 上下文，其余留给系统提示、日期说明和回答。
// 设置里填 0（不限制）时不裁剪记录，全部发给模型。
func summaryRecordBudget(s AISettings) int {
	if normalizeAISettings(s).ContextUnlimited {
		return aiNoBudget
	}
	b := aiBudgetChars(s) * 60 / 100
	if b < 400 {
		b = 400
	}
	if b > 8000 {
		b = 8000
	}
	return b
}

// packSummaryRecords 在预算内优先保留最近记录，选完后恢复时间顺序发给模型。
// 超预算的旧记录不静默丢弃：响应里会给出 Total/SentCount/Truncated。
func packSummaryRecords(records []SearchRecord, budget int) []SearchRecord {
	if budget <= 0 || len(records) == 0 {
		return nil
	}
	ordered := append([]SearchRecord(nil), records...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].Date > ordered[j].Date })
	picked := make([]SearchRecord, 0, len(ordered))
	used := 0
	for _, r := range ordered {
		line := formatSearchRecordLine(r, 220)
		cost := len([]rune(line)) + 1
		if cost > budget {
			continue // 单条太长时跳过后仍可尝试更短的记录
		}
		if used+cost > budget {
			break
		}
		picked = append(picked, r)
		used += cost
	}
	sort.SliceStable(picked, func(i, j int) bool { return picked[i].Date < picked[j].Date })
	return picked
}

func buildAISummarySystem(label string, from, to time.Time, total, sent int, truncated bool, now time.Time) string {
	limit := "250~400 字"
	if label == "今日总结" {
		limit = "150~250 字"
	}
	coverage := "以下记录覆盖该时间段的全部本地记录。"
	if truncated {
		coverage = fmt.Sprintf("该时间段共有 %d 条记录，本次只提供最近且能放入上下文的 %d 条；结论只覆盖这些记录，不得声称覆盖全部。", total, sent)
	}
	return fmt.Sprintf(`你是个人工作记录总结助手。%s
请把给定记录整理成“%s”，时间范围 %s 至 %s。当前本地时间：%s。
只依据记录，不得补造经历、数字或结论。保留关键日期、项目号和未完成事项。
不要把记录编号、note/todo/problem 等内部字段原样念出。
输出纯文本，按四部分组织，“总体概况”先用一句话概括，不得直接写“无”：
一、总体概况
二、主要进展
三、问题与风险
四、下一步计划
某部分没有内容时写“无”。总长度控制在 %s，避免客套话。%s`,
		aiFastInstruction, label, from.Format("2006-01-02"), to.Format("2006-01-02"),
		now.Format("2006-01-02 15:04"), limit, coverage)
}

func buildAISummaryUser(label string, from, to time.Time, records []SearchRecord) string {
	var b strings.Builder
	fmt.Fprintf(&b, "请总结以下%s记录（%s 至 %s）：\n\n", label, from.Format("2006-01-02"), to.Format("2006-01-02"))
	for _, r := range records {
		b.WriteString(formatSearchRecordLine(r, 220))
		b.WriteString("\n")
	}
	return b.String()
}

// Summarize 对指定日/周/月记录做一次直接总结，不走检索规划，避免模型自行缩小范围。
func (c *AIClient) Summarize(ctx context.Context, period string, records []SearchRecord, now time.Time) (*AISummaryResponse, error) {
	from, to, label, err := summaryPeriodRange(period, now)
	if err != nil {
		return nil, err
	}
	filtered := filterSearchRecordsByDate(records, from, to)
	resp := &AISummaryResponse{
		Period: period, Label: label, From: from.Format("2006-01-02"), To: to.Format("2006-01-02"),
		Total: len(filtered),
	}
	if len(filtered) == 0 {
		resp.Answer = "这个时间段没有可总结的记事、待办或问题排查记录。"
		return resp, nil
	}
	budget := summaryRecordBudget(c.settings)
	picked := packSummaryRecords(filtered, budget)
	if len(picked) == 0 {
		return nil, fmt.Errorf("记录内容超过当前上下文 %s，未发送。请在「设置」里调大上下文", aiBudgetLabel(c.settings))
	}
	resp.Budget = aiBudgetForReport(c.settings, budget)
	resp.SentCount = len(picked)
	resp.Truncated = len(picked) < len(filtered)
	for _, r := range picked {
		resp.RecordIDs = append(resp.RecordIDs, r.ID)
	}
	system := buildAISummarySystem(label, from, to, len(filtered), len(picked), resp.Truncated, now)
	user := buildAISummaryUser(label, from, to, picked)
	content, err := c.Chat(ctx, []AIChatMessage{{Role: "system", Content: system}, {Role: "user", Content: user}})
	if err != nil {
		return nil, err
	}
	answer := strings.TrimSpace(cleanAISummaryAnswer(content))
	if answer == "" {
		return nil, fmt.Errorf("模型没有返回可用的总结，请重试")
	}
	resp.Answer = answer
	return resp, nil
}

// cleanAISummaryAnswer 兼容模型给纯文本总结加 ```text / ```markdown 等围栏。
// 现有 stripCodeFence 主要服务 JSON，只识别 json 标签，不能直接用于总结正文。
func cleanAISummaryAnswer(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "```") {
		if nl := strings.IndexByte(s, '\n'); nl >= 0 {
			s = s[nl+1:]
			if end := strings.LastIndex(s, "```"); end >= 0 {
				s = s[:end]
			}
			return strings.TrimSpace(s)
		}
	}
	return strings.TrimSpace(stripCodeFence(s))
}

func buildAISummaryNote(s *AISummaryResponse) string {
	if s == nil || strings.TrimSpace(s.Answer) == "" {
		return ""
	}
	title := s.Label
	if title == "" {
		title = "周期总结"
	}
	if s.From != "" && s.To != "" {
		if s.From == s.To {
			title += "（" + s.From + "）"
		} else {
			title += "（" + s.From + " 至 " + s.To + "）"
		}
	}
	return title + "\n\n" + strings.TrimSpace(s.Answer)
}
