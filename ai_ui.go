package main

import (
	"context"
	"errors"
	"fmt"
	"html"
	"strconv"
	"strings"
	"time"

	"gohl"
)

type aiEvent struct {
	requestID uint64
	kind      string
	text      string
	// partial=true 表示这是流式对话的中间增量：只刷新界面显示，不代表请求结束。
	partial    bool
	generation *AIGeneration
	search     *AISearchResponse
	summary    *AISummaryResponse
	err        error
}

func aiProjectOptions() []AIProjectOption {
	var out []AIProjectOption
	for _, c := range app.data.Categories {
		for _, p := range c.Projects {
			out = append(out, AIProjectOption{
				ID: p.ID, Name: p.Name, Category: c.Name, Aliases: app.data.aliasesOf(p.ID),
			})
		}
	}
	return out
}

func buildSearchRecords() []SearchRecord {
	var out []SearchRecord
	for _, pid := range app.data.allProjectIDs() {
		for _, it := range app.items[pid] {
			text := it.Text
			recordTime := it.Time
			if it.Type == TypeTodo {
				text = "待办：" + text
				if it.Done {
					text += "（已完成）"
					// 已完成待办按完成时间归入总结周期，避免本周完成旧待办却漏掉。
					if !it.DoneTime.IsZero() {
						recordTime = it.DoneTime
					}
				}
			}
			for _, st := range it.SubTodos {
				text += "\n子事项：" + st.Text
			}
			out = append(out, SearchRecord{
				ID: it.ID, Kind: it.Type, Text: truncateRunes(text, 800),
				Date:    recordTime.In(time.Local).Format("2006-01-02 15:04:00"),
				Project: strings.Join(app.data.projectNamesText(itemProjects(it)), "、"),
			})
		}
	}
	for _, p := range app.probs {
		var parts []string
		parts = append(parts, "问题："+p.Name, p.ProfileText)
		// 问题档案可能很早创建，但本周新增过纪实；按最近一次纪实时间归入周期总结。
		recordTime := p.Time
		for _, e := range p.Log {
			parts = append(parts, e.Time.In(time.Local).Format("2006-01-02")+" "+e.Text)
			if e.Time.After(recordTime) {
				recordTime = e.Time
			}
		}
		out = append(out, SearchRecord{
			ID: p.ID, Kind: "problem", Text: truncateRunes(strings.Join(parts, "\n"), 1000),
			Date:    recordTime.In(time.Local).Format("2006-01-02 15:04:00"),
			Project: strings.Join(app.data.projectNamesText(probProjects(p)), "、"),
		})
	}
	return out
}

func openAIDialog() {
	hideAllPanels()
	if app.aiMode == "" {
		app.aiMode = "chat"
	}
	app.data.AI = normalizeAISettings(app.data.AI)
	setProgValue("ai-base-url", app.data.AI.BaseURL)
	setProgValue("ai-api-path", app.data.AI.APIPath)
	setProgValue("ai-model", app.data.AI.Model)
	// 不限制时输入框回显 0，和「设置」里的填法保持一致
	if app.data.AI.ContextUnlimited {
		setProgValue("ai-context-tokens", "0")
	} else {
		setProgValue("ai-context-tokens", fmt.Sprint(app.data.AI.ContextTokens))
	}
	setProgValue("ai-api-key", "")
	app.aiNotice = ""
	renderAIDialog()
	showDialog("dlg-ai-mask")
}

func renderAIDialog() {
	if app.gw == nil {
		return
	}
	renderAITabs()
	settings := app.aiMode == "settings"
	if settings {
		hideDialog("ai-workspace")
		if el := app.gw.GetElementById("ai-settings"); el != nil {
			el.AddClass("show")
			el.SetStyle("display", "block")
			el.Update(true, false, true, false, true)
		}
	} else {
		hideDialog("ai-settings")
		if el := app.gw.GetElementById("ai-workspace"); el != nil {
			el.AddClass("show")
			el.SetStyle("display", "block")
			el.Update(true, false, true, false, true)
		}
		summary := app.aiMode == "summary"
		for _, id := range []string{"ai-compose", "ai-input-hint", "ai-attachments"} {
			if el := app.gw.GetElementById(id); el != nil {
				if summary {
					el.Hide()
				} else {
					el.Show()
				}
			}
		}
		if el := app.gw.GetElementById("ai-summary-panel"); el != nil {
			if summary {
				el.AddClass("show")
				el.SetStyle("display", "block")
				el.Update(true, false, true, false, true)
			} else {
				el.Hide()
			}
		}
		if !summary {
			setAIInputHint()
		}
	}
	renderAIOutput()
	renderAIConfigStatus()
	renderAIAttachments()
	if wrap := app.gw.GetElementById("ai-save-all-wrap"); wrap != nil {
		if app.aiMode == "create" && len(app.aiPending) > 0 {
			wrap.AddClass("show")
			wrap.SetStyle("display", "block")
			wrap.Update(true, false, true, false, true)
		} else {
			wrap.Hide()
		}
	}
}

func renderAITabs() {
	modes := []struct{ id, label string }{
		{"chat", "自由对话"}, {"create", "生成记事/待办"}, {"search", "搜索记录"}, {"summary", "周期总结"}, {"settings", "设置"},
	}
	for _, m := range modes {
		el := app.gw.GetElementById("ai-tab-" + m.id)
		if el == nil {
			continue
		}
		if app.aiMode == m.id {
			el.AddClass("on")
		} else {
			el.RemoveClass("on")
		}
	}
}

func setAIInputHint() {
	placeholder, hint := "请输入问题，例如：帮我回忆一下上周做了什么...", "Shift+Ctrl+Enter 发送，Enter 换行；对话仅保留在本次打开期间。"
	switch app.aiMode {
	case "create":
		placeholder = "例如：今天下午和测试排查了 124A 充电异常，最后确认是线材问题；另外周五前要给出复测报告，比较急。"
		hint = "一句话可同时生成记事和待办；Shift+Ctrl+Enter 发送，Enter 换行。"
	case "search":
		placeholder = "例如：研发 124A 上一次充电异常是怎么解决的？十月二十三号我做了什么？"
		hint = "结合项目列表检索本地记录；Shift+Ctrl+Enter 发送，Enter 换行。"
	case "summary":
		placeholder = ""
		hint = "选择今日、本周或本月，自动读取对应时间段内的本地记录。"
	default:
		_ = placeholder
		_ = hint
	}
	if el := app.gw.GetElementById("ai-input"); el != nil {
		el.SetAttr("placeholder", placeholder)
	}
	if el := app.gw.GetElementById("ai-input-hint"); el != nil {
		el.SetText(hint)
	}
}

func aiText(s string) string {
	return strings.ReplaceAll(html.EscapeString(s), "\n", "<br/>")
}

func renderAIOutput() {
	el := app.gw.GetElementById("ai-output")
	if el == nil {
		return
	}
	var sb strings.Builder
	if app.aiNotice != "" {
		sb.WriteString(`<div class="ai-notice">` + aiText(app.aiNotice) + `</div>`)
	}
	switch app.aiMode {
	case "chat":
		if len(app.aiMessages) == 0 && !app.aiBusy {
			sb.WriteString(`<div class="ai-empty">可以聊天、整理思路，或切换到“生成记事/待办”和“搜索记录”。</div>`)
		}
		for _, msg := range app.aiMessages {
			role := "assistant"
			label := "AI"
			if msg.Role == "user" {
				role = "user"
				label = "我"
			}
			sb.WriteString(`<div class="ai-msg ` + role + `"><div class="ai-msg-label">` + label + `</div><div class="ai-msg-text">` + aiText(msg.Content) + `</div>`)
			if len(msg.Attachments) > 0 {
				names := make([]string, 0, len(msg.Attachments))
				for _, link := range msg.Attachments {
					names = append(names, link.Name)
				}
				sb.WriteString(`<div class="ai-msg-attachments">附件：` + aiText(strings.Join(names, "、")) + `</div>`)
			}
			sb.WriteString(`</div>`)
		}
	case "create":
		if len(app.aiPending) == 0 {
			sb.WriteString(`<div class="ai-empty">输入一段工作内容，AI 会整理成可确认的记事或待办。</div>`)
		}
		for i, d := range app.aiPending {
			sb.WriteString(renderAIDraft(d, i))
		}
	case "search":
		if app.aiSearch == nil {
			sb.WriteString(`<div class="ai-empty">用自然语言查找以前的记事、待办和问题排查记录。</div>`)
		} else {
			r := app.aiSearch
			sb.WriteString(`<div class="ai-answer">` + aiText(r.Result.Answer) + `</div>`)
			if len(r.Requests) > 0 {
				sb.WriteString(`<div class="ai-search-meta">AI 取数：` + aiText(strings.Join(r.Requests, "；")) + `</div>`)
			}
			if r.Total > 0 {
				meta := "本地共 " + fmt.Sprint(r.Total) + " 条记录，本次取 " + fmt.Sprint(r.SentCount) + " 条作为上下文"
				if r.Budget > 0 {
					meta += "（上下文预算 " + fmt.Sprint(r.Budget) + " 字符）"
				}
				sb.WriteString(`<div class="ai-search-meta">` + meta + `。</div>`)
			}
			if len(r.Result.RecordIDs) > 0 {
				title := "相关记录"
				if r.SourcesInferred {
					title = "相关记录（模型未标注来源，以下为本次提供给模型的记录）"
				}
				sb.WriteString(`<div class="ai-source-title">` + title + `</div>`)
				for _, id := range r.Result.RecordIDs {
					if rec, ok := app.aiRecords[id]; ok {
						sb.WriteString(renderAISearchRecord(rec))
					}
				}
			}
		}
	case "summary":
		if app.aiSummary == nil {
			sb.WriteString(`<div class="ai-empty">选择今日、本周或本月总结，AI 会读取对应时间段的记事、待办和问题排查记录。</div>`)
		} else {
			r := app.aiSummary
			title := r.Label + "（" + r.From + " 至 " + r.To + "）"
			sb.WriteString(`<div class="ai-summary-head">` + aiText(title) + `</div>`)
			sb.WriteString(`<div class="ai-answer">` + aiText(r.Answer) + `</div>`)
			meta := fmt.Sprintf("本地共 %d 条记录，本次总结 %d 条", r.Total, r.SentCount)
			if r.Truncated {
				meta += fmt.Sprintf("；另有 %d 条因上下文限制未发送", r.Total-r.SentCount)
			}
			if r.Budget > 0 {
				meta += fmt.Sprintf("（记录预算 %d 字符）", r.Budget)
			}
			sb.WriteString(`<div class="ai-search-meta">` + aiText(meta) + `。</div>`)
			sb.WriteString(`<div class="ai-summary-actions"><div class="btn-sm primary" data-act="ai-summary-note">另存为记事</div></div>`)
		}
	}
	if app.aiBusy {
		// 流式对话：把已经收到的正文先显示出来，边生成边刷新，而不是只挂着“正在思考”。
		if app.aiMode == "chat" && app.aiStreamText != "" {
			sb.WriteString(`<div class="ai-msg assistant"><div class="ai-msg-label">AI</div><div class="ai-msg-text">` +
				aiText(app.aiStreamText) + `<span class="ai-cursor">▍</span></div></div>`)
		}
		sb.WriteString(`<div class="ai-status" id="ai-status-line">` + aiText(aiProgressLabel()) + `</div>`)
	}
	el.SetHtml(sb.String())
	if wrap := app.gw.GetElementById("ai-save-all-wrap"); wrap != nil {
		if app.aiMode == "create" && len(app.aiPending) > 0 {
			wrap.AddClass("show")
			wrap.SetStyle("display", "block")
			wrap.Update(true, false, true, false, true)
		} else {
			wrap.Hide()
		}
	}
	if app.aiBusy || len(app.aiMessages) > 0 || len(app.aiPending) > 0 || app.aiSearch != nil || app.aiSummary != nil {
		el.SetAttr("scroll-top", "1000000")
	}
}

// aiProgressLabel 等待中的状态文案：在做什么 + 已等待多久（+ 流式已收到的字数）。
// 本地模型首次加载可能十几秒没动静，有这行字用户才知道程序还活着。
func aiProgressLabel() string {
	label := "正在思考"
	switch app.aiMode {
	case "search":
		label = "正在检索历史记录"
	case "create":
		label = "正在整理内容"
	case "summary":
		label = "正在总结这段时间的记录"
	case "settings":
		label = "正在测试连接"
	}
	seconds := int(time.Since(app.aiBusySince).Seconds())
	if seconds < 0 {
		seconds = 0
	}
	out := label + "…"
	if seconds > 0 {
		out += fmt.Sprintf(" 已等待 %d 秒", seconds)
	}
	if app.aiMode == "chat" && app.aiStreamText != "" {
		out += fmt.Sprintf("，已收到 %d 字", len([]rune(app.aiStreamText)))
	}
	return out
}

// refreshAIProgress 只改状态行文字，不重建整个输出区，避免每半秒闪一次。
func refreshAIProgress() {
	if !app.aiBusy || app.gw == nil {
		return
	}
	if el := app.gw.GetElementById("ai-status-line"); el != nil {
		el.SetText(aiProgressLabel())
	}
	// 设置页的“测试连接”没有输出区状态行，进度写在配置状态行上。
	if app.aiMode == "settings" {
		if el := app.gw.GetElementById("ai-config-status"); el != nil {
			el.SetText(aiProgressLabel())
		}
	}
}

// ensureAIProgressTick 等待期间每 500ms 刷新一次“已等待 N 秒”，请求结束就自动停链。
func ensureAIProgressTick() {
	if app.aiTickActive {
		return
	}
	app.aiTickActive = true
	var tick func()
	tick = func() {
		if !app.aiBusy || app.gw == nil {
			app.aiTickActive = false
			return
		}
		refreshAIProgress()
		app.gw.SetTimer(500, tick)
	}
	app.gw.SetTimer(500, tick)
}

func renderAIAttachments() {
	if app.gw == nil {
		return
	}
	el := app.gw.GetElementById("ai-attachment-list")
	if el == nil {
		return
	}
	if len(app.aiAttachments) == 0 {
		el.SetHtml(`<div class="links-empty">未添加附件</div>`)
		return
	}
	var sb strings.Builder
	for _, p := range app.aiAttachments {
		name := baseName(p)
		sb.WriteString(`<div class="link-edit-row" data-path="` + html.EscapeString(p) + `"><span class="link-edit-path" title="` + html.EscapeString(p) + `">` + html.EscapeString(name) +
			`</span><div class="link-edit-del" data-act="link-del">×</div></div>`)
	}
	el.SetHtml(sb.String())
}

func renderAIDraft(d AIDraft, index int) string {
	typeLabel := "记事"
	if d.Type == TypeTodo {
		typeLabel = "待办"
	}
	prio := map[string]string{"urgent": "紧急", "normal": "普通", "low": "非紧急"}[d.Priority]
	projects := []string{noneProjectName}
	if len(d.ProjectIDs) > 0 {
		projects = nil
		for _, id := range d.ProjectIDs {
			projects = append(projects, app.data.projectName(id))
		}
	}
	meta := d.Date + " " + d.Time
	if d.Type == TypeTodo {
		meta += " · " + prio
		if d.DueDate != "" {
			meta += " · 截止 " + d.DueDate + " " + d.DueTime
		}
	}
	meta += " · " + strings.Join(projects, "、")
	var sb strings.Builder
	sb.WriteString(`<div class="ai-draft"><div class="ai-draft-head"><span class="tag">` + typeLabel + `</span><span class="ai-draft-meta">` + html.EscapeString(meta) + `</span></div>`)
	sb.WriteString(`<div class="ai-draft-text">` + aiText(d.Text) + `</div>`)
	if len(d.SubTodos) > 0 {
		sb.WriteString(`<div class="ai-draft-subs">`)
		for _, sub := range d.SubTodos {
			sb.WriteString(`<div>· ` + aiText(sub) + `</div>`)
		}
		sb.WriteString(`</div>`)
	}
	if len(d.Links) > 0 {
		names := make([]string, 0, len(d.Links))
		for _, link := range d.Links {
			names = append(names, link.Name)
		}
		sb.WriteString(`<div class="ai-draft-links">附件：` + aiText(strings.Join(names, "、")) + `</div>`)
	}
	sb.WriteString(`<div class="ai-draft-acts"><div class="btn-sm primary" data-act="ai-save-item" data-index="` + fmt.Sprint(index) + `">保存</div><div class="btn-sm" data-act="ai-edit-item" data-index="` + fmt.Sprint(index) + `">复制修改</div></div></div>`)
	return sb.String()
}

func renderAISearchRecord(r SearchRecord) string {
	kind := map[string]string{"note": "记事", "todo": "待办", "problem": "问题排查"}[r.Kind]
	if kind == "" {
		kind = "记录"
	}
	text := truncateRunes(r.Text, 260)
	return `<div class="ai-source" data-act="ai-open-record" data-id="` + html.EscapeString(r.ID) + `">` +
		`<div class="ai-source-head"><span class="tag">` + kind + `</span><span class="ai-source-meta">` + html.EscapeString(r.Date+" · "+r.Project) + `</span></div>` +
		`<div class="ai-source-text">` + aiText(text) + `</div></div>`
}

func renderAIConfigStatus() {
	el := app.gw.GetElementById("ai-config-status")
	if el == nil {
		return
	}
	keyState := "未保存密钥（本地服务可留空）"
	if key, err := loadAIAPIKey(); err == nil && key != "" {
		keyState = "密钥已加密保存"
	} else if err != nil {
		keyState = err.Error()
	}
	contextLabel := "上下文不限制"
	if !app.data.AI.ContextUnlimited {
		contextLabel = "上下文 " + fmt.Sprint(normalizeAISettings(app.data.AI).ContextTokens) + " tokens"
	}
	el.SetText("当前模型：" + app.data.AI.Model + "；" + contextLabel + "；" + keyState)
}

// trimChatMessages 从最早的消息开始丢弃，直到总字数落在预算内。
func trimChatMessages(msgs []AIChatMessage, budget int) []AIChatMessage {
	if budget <= 0 {
		return nil
	}
	total := 0
	start := len(msgs)
	for i := len(msgs) - 1; i >= 0; i-- {
		cost := len([]rune(msgs[i].Content)) + 8
		if total+cost > budget {
			break
		}
		total += cost
		start = i
	}
	return msgs[start:]
}

func isAISendKeyEvent(cmd, keyCode, altState uint32) bool {
	return cmd == gohl.KEY_DOWN && keyCode == 0x0D &&
		altState&(gohl.CONTROL_KEY_PRESSED|gohl.SHIFT_KEY_PRESSED) == gohl.CONTROL_KEY_PRESSED|gohl.SHIFT_KEY_PRESSED
}

func isAISendShortcut(elem *gohl.Element, params *gohl.KeyParams) bool {
	if elem == nil || params == nil || !isAISendKeyEvent(params.Cmd, params.KeyCode, params.AltState) {
		return false
	}
	for e := elem; e != nil; e = e.Parent() {
		if id, ok := e.Attr("id"); ok {
			if id == "ai-input" {
				return true
			}
			if id == "dlg-ai-mask" || id == "ai-workspace" {
				return false
			}
		}
	}
	return false
}

func onAppKey(elem *gohl.Element, params *gohl.KeyParams) bool {
	if !isAISendShortcut(elem, params) {
		return false
	}
	startAISend()
	return true
}

func setAIBusy(busy bool) {
	app.aiBusy = busy
	if busy {
		app.aiStreamText = ""
		app.aiBusySince = time.Now()
		ensureAIProgressTick()
	} else {
		app.aiStreamText = ""
	}

	if btn := app.gw.GetElementById("ai-send"); btn != nil {
		btn.SetState(gohl.STATE_DISABLED, busy)
		if busy {
			btn.SetText("处理中")
		} else {
			btn.SetText("发送")
		}
	}
	for _, id := range []string{"ai-pick-file", "ai-pick-folder", "ai-summary-day", "ai-summary-week", "ai-summary-month"} {
		if btn := app.gw.GetElementById(id); btn != nil {
			btn.SetState(gohl.STATE_DISABLED, busy)
		}
	}
	// 各页签的停止按钮独立显示：总结页隐藏了输入区，不能用输入框旁的按钮。
	for _, id := range []string{"ai-stop", "ai-summary-stop"} {
		if stop := app.gw.GetElementById(id); stop != nil {
			if busy {
				stop.SetStyle("display", "block")
			} else {
				stop.SetStyle("display", "none")
			}
			stop.Update(true, false, true, false, true)
		}
	}
}

// stopAISend 中断在途的模型请求。
// 模型可能还在算，但界面立刻回到可操作状态，不必一直等到 120 秒超时。
// 递增 requestID 让在途结果回来时被 handleAIEvent 丢弃，不会覆盖「已中断」提示。
func stopAISend() {
	if app.aiCancel != nil {
		app.aiCancel()
		app.aiCancel = nil
	}
	if !app.aiBusy {
		return
	}
	app.aiRequestID++
	// setAIBusy(false) 会清掉流式缓冲，先把已收到的部分取出来留档
	partial := strings.TrimSpace(app.aiStreamText)
	setAIBusy(false)
	if app.aiMode == "chat" && partial != "" {
		app.aiMessages = append(app.aiMessages, AIChatMessage{
			Role:    "assistant",
			Content: partial + "\n（已中断，以上不是完整回答）",
		})
	}
	app.aiNotice = "已中断本次请求，可以继续输入。"
	renderAIOutput()
}

// aiFriendlyError 把 context 的取消/超时翻译成用户能看懂的提示。
func aiFriendlyError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("等待模型超时（%s）已停止。请确认模型已加载，或先点「停止」再重试", aiRequestTimeout)
	}
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("请求已中断")
	}
	return err
}

func startAISend() {
	if app.aiBusy || app.aiMode == "settings" || app.aiMode == "summary" {
		return
	}
	input := strings.TrimSpace(app.gw.GetElementValue("ai-input"))
	if input == "" {
		app.aiNotice = "请先输入内容。"
		renderAIOutput()
		return
	}
	key, err := loadAIAPIKey()
	if err != nil {
		app.aiNotice = err.Error()
		renderAIOutput()
		return
	}
	client, err := NewAIClient(app.data.AI, key)
	if err != nil {
		app.aiNotice = err.Error()
		renderAIOutput()
		return
	}

	// 附件先在本地组装并做长度检查；任何一步失败都不发模型请求。
	attachmentContext := ""
	var attachmentLinks []Link
	if len(app.aiAttachments) > 0 {
		attachmentContext, attachmentLinks, err = buildAIAttachmentContext(app.aiAttachments, aiBudgetChars(app.data.AI))
		if err != nil {
			app.aiNotice = err.Error()
			renderAIOutput()
			return
		}
		client = client.WithStrictInputBudget()
	}
	modelInput := input
	if attachmentContext != "" {
		modelInput += "\n\n" + attachmentContext
	}

	app.aiNotice = ""
	app.aiRequestID++
	requestID := app.aiRequestID
	mode := app.aiMode
	now := time.Now()
	projects := aiProjectOptions()
	var messages []AIChatMessage
	if mode == "chat" {
		// 上下文预算内保留最近的对话，超出部分不再发给模型（塞不进去，发了也被截断）
		quoteBudget := aiBudgetChars(app.data.AI) * 60 / 100
		app.aiMessages = trimChatMessages(app.aiMessages, quoteBudget-len([]rune(modelInput)))
		messages = append([]AIChatMessage{}, app.aiMessages...)
		messages = append([]AIChatMessage{{Role: "system", Content: aiConversationSystem(projects)}}, messages...)
		messages = append(messages, AIChatMessage{Role: "user", Content: modelInput})
		// 界面只回显原始输入和附件名，不把整篇文件正文塞进聊天记录。
		app.aiMessages = append(app.aiMessages, AIChatMessage{Role: "user", Content: input, Attachments: attachmentLinks})
		setProgValue("ai-input", "")
	}
	records := buildSearchRecords()
	setAIBusy(true)
	renderAIOutput()
	// 保存 cancel 供「停止」按钮、关闭对话框、退出程序时中断
	ctx, cancel := context.WithTimeout(context.Background(), aiRequestTimeout)
	app.aiCancel = cancel
	go func() {
		event := aiEvent{requestID: requestID, kind: mode, text: input}
		defer func() {
			cancel()
			pushAIEvent(event)
		}()
		// 先确认模型名在服务列表里：LM Studio 遇到不存在的模型会挂起不返回，
		// 直接发对话请求会让界面一直等到超时（这正是"干等、无法中断"的根源）。
		if modelErr := client.EnsureModel(ctx); modelErr != nil {
			event.err = modelErr
			return
		}
		switch mode {
		case "chat":
			// 流式接收：模型每吐一段就刷新界面，用户能看到字在长出来。
			reply, chatErr := client.ChatStream(ctx, messages, func(text string) {
				pushAIPartial(requestID, text)
			})
			if chatErr != nil {
				event.err = chatErr
			} else {
				event.text = reply
			}
		case "create":
			generation, genErr := client.Generate(ctx, modelInput, projects, now)
			if genErr != nil {
				event.err = genErr
			} else {
				for i := range generation.Items {
					generation.Items[i].Links = append([]Link(nil), attachmentLinks...)
				}
				event.generation = generation
			}
		case "search":
			result, searchErr := client.Search(ctx, modelInput, records, projects, now)
			if searchErr != nil {
				event.err = searchErr
			} else {
				event.search = result
			}
		}
	}()
}

// startAISummary 按日/周/月读取本地记录并直接请求模型总结。
func startAISummary(period string) {
	if app.aiBusy || app.aiMode != "summary" {
		return
	}
	now := time.Now()
	_, _, label, err := summaryPeriodRange(period, now)
	if err != nil {
		app.aiNotice = err.Error()
		renderAIOutput()
		return
	}
	key, err := loadAIAPIKey()
	if err != nil {
		app.aiNotice = err.Error()
		renderAIOutput()
		return
	}
	client, err := NewAIClient(app.data.AI, key)
	if err != nil {
		app.aiNotice = err.Error()
		renderAIOutput()
		return
	}
	// 总结记录由程序按日期范围确定，必须严格预算，超限时不能偷偷重发更少内容。
	client = client.WithStrictInputBudget()
	records := buildSearchRecords()
	app.aiNotice = ""
	app.aiSummary = nil
	app.aiRequestID++
	requestID := app.aiRequestID
	setAIBusy(true)
	renderAIOutput()
	ctx, cancel := context.WithTimeout(context.Background(), aiRequestTimeout)
	app.aiCancel = cancel
	go func() {
		event := aiEvent{requestID: requestID, kind: "summary", text: label}
		defer func() {
			cancel()
			pushAIEvent(event)
		}()
		if modelErr := client.EnsureModel(ctx); modelErr != nil {
			event.err = modelErr
			return
		}
		event.summary, event.err = client.Summarize(ctx, period, records, now)
	}()
}

// pushAIEvent 由后台请求调用：结果放进 channel 后立刻唤醒主线程处理，
// 这样空闲时一个 AI 定时器都不用开。
func pushAIEvent(event aiEvent) {
	app.aiEvents <- event
	if trayHwnd != 0 {
		if r, _, _ := procPostMessage.Call(trayHwnd, wmAIResult, 0, 0); r != 0 {
			return
		}
	}
	// 兜底：托盘消息窗口没建起来（或 PostMessage 失败）时退回定时器轮询
	ensureAIPoll()
}

// pushAIPartial 由流式回调调用：把“目前累计到的正文”送回主线程刷新界面。
// 增量是非阻塞发送——缓冲区满就直接丢掉这条，下一条会带上更全的文本，
// 绝不能因为界面没来得及刷就把模型请求卡住。
func pushAIPartial(requestID uint64, text string) {
	select {
	case app.aiEvents <- aiEvent{requestID: requestID, kind: "chat", text: text, partial: true}:
	default:
		return
	}
	if trayHwnd != 0 {
		if r, _, _ := procPostMessage.Call(trayHwnd, wmAIResult, 0, 0); r != 0 {
			return
		}
	}
	ensureAIPoll()
}

// drainAIEvents 在主线程取空待处理结果
func drainAIEvents() {
	for {
		select {
		case event := <-app.aiEvents:
			handleAIEvent(event)
		default:
			return
		}
	}
}

// ensureAIPoll 兜底轮询：只有在托盘消息窗口不可用、PostMessage 失败时才会启动，
// 且仅在等待模型回包期间运行，回包一到就自动停链。
func ensureAIPoll() {
	if app.aiPolling {
		return
	}
	app.aiPolling = true
	var tick func()
	tick = func() {
		drainAIEvents()
		if app.aiBusy {
			app.gw.SetTimer(250, tick)
		} else {
			app.aiPolling = false
		}
	}
	app.gw.SetTimer(250, tick)
}

func handleAIEvent(event aiEvent) {
	if event.requestID != app.aiRequestID {
		return
	}
	// 流式中间结果：只更新已收到的正文，请求还在跑，不能动 busy/cancel 状态
	if event.partial {
		app.aiStreamText = event.text
		renderAIOutput()
		return
	}
	// 结果已到，释放 cancel，避免稍后误取消新请求
	if app.aiCancel != nil {
		app.aiCancel()
		app.aiCancel = nil
	}
	event.err = aiFriendlyError(event.err)
	setAIBusy(false)
	switch event.kind {
	case "test":
		if event.err != nil {
			app.aiNotice = "连接失败：" + event.err.Error()
		} else {
			app.aiNotice = event.text
		}
		if el := app.gw.GetElementById("ai-config-status"); el != nil {
			el.SetText(app.aiNotice)
		}
		return
	case "chat":
		if event.err != nil {
			app.aiNotice = "对话失败：" + event.err.Error()
		} else {
			app.aiMessages = append(app.aiMessages, AIChatMessage{Role: "assistant", Content: event.text})
		}
	case "create":
		if event.err != nil {
			app.aiNotice = "生成失败：" + event.err.Error()
		} else {
			app.aiPending = event.generation.Items
			app.aiNotice = event.generation.Reply
			if len(app.aiPending) == 0 && app.aiNotice == "" {
				app.aiNotice = "没有识别出可保存的记事或待办。"
			}
		}
	case "summary":
		if event.err != nil {
			app.aiNotice = "总结失败：" + event.err.Error()
		} else {
			app.aiSummary = event.summary
		}
	case "search":
		app.aiRecords = map[string]SearchRecord{}
		for _, rec := range buildSearchRecords() {
			app.aiRecords[rec.ID] = rec
		}
		if event.err != nil {
			fallback := LocalSearchFallback(buildSearchRecords(), event.text, 20)
			ids := make([]string, 0, len(fallback))
			for _, rec := range fallback {
				if searchRecordScore(rec, []string{event.text}) > 0 {
					ids = append(ids, rec.ID)
				}
			}
			answer := "模型搜索失败，已改为显示本地关键词匹配结果。"
			if len(ids) == 0 {
				answer = "模型搜索失败，本地关键词也没有匹配到记录。请检查模型配置后重试。"
			}
			app.aiSearch = &AISearchResponse{Result: AISearchResult{Answer: answer, RecordIDs: ids}, Total: len(app.aiRecords)}
			app.aiNotice = "搜索失败：" + event.err.Error()
		} else {
			app.aiSearch = event.search
		}
	}
	if event.err == nil && event.kind != "summary" {
		// 成功发送后清空附件；生成草稿已复制链接，失败时保留供用户重试。
		// 周期总结不使用附件，不清空用户在别的页签预先选好的附件。
		app.aiAttachments = nil
		renderAIAttachments()
	}
	renderAIOutput()
}

func saveAISettings() {
	// 上下文长度：填 0 = 不限制；留空回落到默认长度；填了但不是数字/负数就当场提示，不静默改值。
	rawTokens := strings.TrimSpace(app.gw.GetElementValue("ai-context-tokens"))
	contextTokens := 0
	unlimited := false
	if rawTokens != "" {
		parsed, err := strconv.Atoi(rawTokens)
		if err != nil {
			app.aiNotice = "上下文长度请填数字；填 0 表示不限制，留空则用默认值。"
			renderAIOutput()
			return
		}
		if parsed < 0 {
			app.aiNotice = "上下文长度不能是负数；填 0 表示不限制。"
			renderAIOutput()
			return
		}
		if parsed == 0 {
			unlimited = true
		}
		contextTokens = parsed
	}
	settings := normalizeAISettings(AISettings{
		BaseURL:          strings.TrimSpace(app.gw.GetElementValue("ai-base-url")),
		APIPath:          strings.TrimSpace(app.gw.GetElementValue("ai-api-path")),
		Model:            strings.TrimSpace(app.gw.GetElementValue("ai-model")),
		ContextTokens:    contextTokens,
		ContextUnlimited: unlimited,
	})
	if err := settings.Validate(); err != nil {
		app.aiNotice = err.Error()
		renderAIOutput()
		return
	}
	oldSettings := app.data.AI
	app.data.AI = settings
	if err := saveData(app.data); err != nil {
		app.data.AI = oldSettings
		app.aiNotice = "配置保存失败：" + err.Error()
		renderAIOutput()
		return
	}
	key := strings.TrimSpace(app.gw.GetElementValue("ai-api-key"))
	setProgValue("ai-api-key", "")
	app.aiNotice = "配置已保存。"
	if key != "" {
		if err := saveAIAPIKey(key); err != nil {
			app.aiNotice = "配置已保存，但 API 密钥保存失败：" + err.Error()
		}
	}
	renderAIConfigStatus()
	renderAIOutput()
}

func startAITest() {
	if app.aiBusy {
		return
	}
	settings := normalizeAISettings(AISettings{
		BaseURL: strings.TrimSpace(app.gw.GetElementValue("ai-base-url")),
		APIPath: strings.TrimSpace(app.gw.GetElementValue("ai-api-path")),
		Model:   strings.TrimSpace(app.gw.GetElementValue("ai-model")),
	})
	if err := settings.Validate(); err != nil {
		app.aiNotice = err.Error()
		renderAIOutput()
		return
	}
	key, err := loadAIAPIKey()
	if err != nil {
		app.aiNotice = err.Error()
		renderAIOutput()
		return
	}
	if inputKey := strings.TrimSpace(app.gw.GetElementValue("ai-api-key")); inputKey != "" {
		key = inputKey
	}
	client, err := NewAIClient(settings, key)
	if err != nil {
		app.aiNotice = err.Error()
		renderAIOutput()
		return
	}
	app.aiRequestID++
	requestID := app.aiRequestID
	app.aiNotice = "正在测试连接..."
	setAIBusy(true)
	if el := app.gw.GetElementById("ai-config-status"); el != nil {
		el.SetText(app.aiNotice)
	}
	ensureAIPoll()
	ctx, cancel := context.WithTimeout(context.Background(), aiRequestTimeout)
	app.aiCancel = cancel
	go func() {
		defer cancel()
		event := aiEvent{requestID: requestID, kind: "test"}
		if modelErr := client.EnsureModel(ctx); modelErr != nil {
			event.err = modelErr
		} else {
			event.text, event.err = client.TestConnection(ctx)
		}
		pushAIEvent(event)
	}()
}

func clearAIAPIKey() {
	if !confirmBox(uintptr(app.gw.GetHwnd()), "清除 API 密钥", "确定清除本机保存的 API 密钥吗？\n以后使用模型时需要重新输入。") {
		return
	}
	if err := saveAIAPIKey(""); err != nil {
		app.aiNotice = err.Error()
	} else {
		setProgValue("ai-api-key", "")
		app.aiNotice = "API 密钥已清除。"
	}
	renderAIConfigStatus()
	renderAIOutput()
}

func itemFromAIDraft(d AIDraft) (Item, bool) {
	if d.Text == "" || (d.Type != TypeNote && d.Type != TypeTodo) {
		return Item{}, false
	}
	it := Item{
		ID: newID(), Type: d.Type, Text: d.Text,
		Time:  parseDateTime(d.Date, d.Time),
		Links: append([]Link(nil), d.Links...),
	}
	if d.Type == TypeTodo {
		it.Urgent = d.Priority == "urgent"
		it.Low = d.Priority == "low"
		it.DueDate = d.DueDate
		it.DueTime = d.DueTime
		for _, text := range d.SubTodos {
			it.SubTodos = append(it.SubTodos, SubTodo{ID: newID(), Text: text})
		}
	}
	ids := make([]string, 0, len(d.ProjectIDs))
	for _, id := range d.ProjectIDs {
		if _, _, ok := app.data.findProjectFull(id); ok {
			ids = append(ids, id)
		}
	}
	setItemProjects(&it, ids)
	return it, true
}

func saveAIDraft(d AIDraft) error {
	it, ok := itemFromAIDraft(d)
	if !ok {
		return fmt.Errorf("待保存内容为空或类型不正确")
	}
	app.items[it.ProjectID] = append(app.items[it.ProjectID], it)
	if err := saveProjectItems(it.ProjectID, app.items[it.ProjectID]); err != nil {
		app.items[it.ProjectID] = app.items[it.ProjectID][:len(app.items[it.ProjectID])-1]
		return fmt.Errorf("保存失败：%w", err)
	}
	return nil
}

func saveAIItem(index int) {
	if index < 0 || index >= len(app.aiPending) {
		return
	}
	if err := saveAIDraft(app.aiPending[index]); err != nil {
		app.aiNotice = err.Error()
		renderAIOutput()
		return
	}
	app.aiPending = append(app.aiPending[:index], app.aiPending[index+1:]...)
	app.aiNotice = "已保存。"
	renderList()
	renderAIOutput()
}

func saveAllAIItems() {
	if len(app.aiPending) == 0 {
		return
	}
	remaining := make([]AIDraft, 0, len(app.aiPending))
	saved := 0
	var failures []string
	for _, d := range app.aiPending {
		if err := saveAIDraft(d); err != nil {
			remaining = append(remaining, d)
			failures = append(failures, err.Error())
		} else {
			saved++
		}
	}
	app.aiPending = remaining
	app.aiNotice = fmt.Sprintf("已保存 %d 条。", saved)
	if len(failures) > 0 {
		app.aiNotice += " 未保存：" + strings.Join(failures, "；")
	}
	renderList()
	renderAIOutput()
}

func editAIItem(index int) {
	if index < 0 || index >= len(app.aiPending) {
		return
	}
	d := app.aiPending[index]
	// 复制到编辑窗口，但保留原草稿；取消编辑或保存失败都不会丢失生成结果。
	app.aiNotice = "已复制到编辑窗口，原草稿仍保留；取消不会丢失。"
	hideDialog("dlg-ai-mask")
	if d.Type == TypeTodo {
		openTodoDialog("")
		setProgValue("todo-text", d.Text)
		setTodoPriority(d.Priority)
		refreshDueInputs(d.DueDate, d.DueTime)
		refreshDateTimeInputs("todo-time-row", "todo-date", "todo-time", d.Date, d.Time, "时间")
		app.todoProjIDs = d.ProjectIDs
		app.todoCatID = ""
		if len(d.ProjectIDs) > 0 {
			app.todoCatID = app.data.projectCategoryID(d.ProjectIDs[0])
		}
		app.draftSubs = nil
		for _, text := range d.SubTodos {
			app.draftSubs = append(app.draftSubs, SubTodo{ID: newID(), Text: text})
		}
		app.gw.GetElementById("todo-cat-label").SetText(catDisplayName(app.todoCatID))
		renderDraftSubs()
		renderProjSelection("todo")
		app.todoDraftLinks = nil
		for _, link := range d.Links {
			app.todoDraftLinks = append(app.todoDraftLinks, link.Path)
		}
		renderTodoDraftLinks()
	} else {
		openNoteDialog("")
		setProgValue("note-text", d.Text)
		refreshDateTimeInputs("note-time-row", "note-date", "note-time", d.Date, d.Time, "时间")
		app.noteProjIDs = d.ProjectIDs
		app.noteCatID = ""
		if len(d.ProjectIDs) > 0 {
			app.noteCatID = app.data.projectCategoryID(d.ProjectIDs[0])
		}
		app.gw.GetElementById("note-cat-label").SetText(catDisplayName(app.noteCatID))
		renderProjSelection("note")
		app.draftLinks = nil
		for _, link := range d.Links {
			app.draftLinks = append(app.draftLinks, link.Path)
		}
		renderDraftLinks()
	}
}

// editAISummaryAsNote 把总结复制到记事编辑框，用户可改项目、时间后再保存。
func editAISummaryAsNote() {
	text := buildAISummaryNote(app.aiSummary)
	if text == "" {
		return
	}
	hideDialog("dlg-ai-mask")
	openNoteDialog("")
	setProgValue("note-text", text)
}

func openAISearchRecord(id string) {
	rec, ok := app.aiRecords[id]
	if !ok {
		return
	}
	hideDialog("dlg-ai-mask")
	if rec.Kind == "problem" {
		openProbDialog(id)
	} else if it := app.findItem(id); it != nil {
		if it.Type == TypeTodo {
			openTodoDialog(id)
		} else {
			openNoteDialog(id)
		}
	}
}
