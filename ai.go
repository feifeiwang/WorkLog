package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	defaultAIBaseURL = "http://127.0.0.1:1234/v1"
	defaultAIPath    = "/chat/completions"
	defaultAIModel   = "google/gemma-4-e2b"
	maxAIResponseLen = 8 << 20
	// aiRequestTimeout 单次请求的最长等待时间。期间用户可以随时点「停止」中断，
	// 不必等到超时；本地模型首次加载较慢，所以这里留得比较宽。
	aiRequestTimeout = 130 * time.Second
	// aiConnectTimeout TCP 连接阶段的最长等待，地址不通时快速失败而不是干等
	aiConnectTimeout = 8 * time.Second
	// defaultAIContextTokens 模型上下文长度默认值：LM Studio 里 gemma-4-e2b 默认 1792，
	// 先按最保守的情况留余量，用户可在设置里按实际模型改大。
	defaultAIContextTokens = 1792
	minAIContextTokens     = 512
	maxAIContextTokens     = 131072
	// aiNoBudget 是「上下文不限制」（设置里填 0）时使用的预算哨兵，
	// 大到任何打包/截断逻辑都等于不裁剪；真正的上限由模型服务自己判断。
	aiNoBudget = 1 << 30
	// aiAttachmentReadRuneCap 即使选择不限制，单个文本附件最多也只读这么多字符，
	// 避免误选一个超大文件把内存撑爆。
	aiAttachmentReadRuneCap = 200000
	// aiPromptCatalogBudget 生成提示词里项目清单的字符预算。
	// 本地小模型（gemma-4-e2b）默认上下文只有 1792 tokens，清单过长会挤掉格式要求。
	aiPromptCatalogBudget = 420
)

func defaultAISettings() AISettings {
	return AISettings{BaseURL: defaultAIBaseURL, APIPath: defaultAIPath, Model: defaultAIModel, ContextTokens: defaultAIContextTokens}
}

func normalizeAISettings(s AISettings) AISettings {
	d := defaultAISettings()
	s.BaseURL = strings.TrimSpace(s.BaseURL)
	s.APIPath = strings.TrimSpace(s.APIPath)
	s.Model = strings.TrimSpace(s.Model)
	if s.BaseURL == "" {
		s.BaseURL = d.BaseURL
	}
	if s.APIPath == "" {
		s.APIPath = d.APIPath
	}
	if s.Model == "" {
		s.Model = d.Model
	}
	// 上下文长度：填 0 = 不限制（不再钳制，也不做超限拦截）；留空或负数按默认值。
	if s.ContextUnlimited {
		s.ContextTokens = 0
		return s
	}
	if s.ContextTokens <= 0 {
		s.ContextTokens = d.ContextTokens
	}
	if s.ContextTokens < minAIContextTokens {
		s.ContextTokens = minAIContextTokens
	}
	if s.ContextTokens > maxAIContextTokens {
		s.ContextTokens = maxAIContextTokens
	}
	return s
}

// Endpoint 拼接 API 域名与路径，兼容域名已带 /v1 的常见填法。
func (s AISettings) Endpoint() (string, error) {
	s = normalizeAISettings(s)
	u, err := url.Parse(s.BaseURL)
	if err != nil {
		return "", fmt.Errorf("API 域名格式不正确：%w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("API 域名需包含 http:// 或 https:// 和主机地址")
	}
	if u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return "", fmt.Errorf("API 域名不能包含查询参数、片段或用户信息")
	}
	apiPath := s.APIPath
	if strings.HasPrefix(apiPath, "http://") || strings.HasPrefix(apiPath, "https://") {
		return "", fmt.Errorf("API 路径只需填写 /chat/completions，不需要再填域名")
	}
	if !strings.HasPrefix(apiPath, "/") {
		apiPath = "/" + apiPath
	}
	pu, err := url.Parse(apiPath)
	if err != nil || pu.RawQuery != "" || pu.Fragment != "" {
		return "", fmt.Errorf("API 路径格式不正确")
	}
	basePath := strings.TrimRight(u.Path, "/")
	apiPathValue := pu.Path
	if basePath == "" || apiPathValue == "" {
		u.Path = basePath + apiPathValue
	} else if strings.HasSuffix(basePath, apiPathValue) {
		u.Path = basePath
	} else {
		u.Path = basePath + apiPathValue
	}
	u.RawPath = ""
	return u.String(), nil
}

func (s AISettings) Validate() error {
	_, err := s.Endpoint()
	if err != nil {
		return err
	}
	if strings.TrimSpace(s.Model) == "" {
		return fmt.Errorf("请填写模型名称")
	}
	return nil
}

// thinkingPrefill 返回用于跳过深度思考的 assistant 预填内容，空串表示不预填。
// LM Studio 0.4.7 会忽略 chat_template_kwargs / reasoning_effort / thinking_budget，
// 但在 messages 末尾追加一条 assistant 消息、把“思考通道”先写完，模型就会直接输出
// 正文：本地实测 Qwen3.5 与 Gemma 都由约 3.6 秒降到 1 秒左右。
// 只对本机这两个已知模板生效，其他服务和模型保持原样，不影响可编辑配置。
func thinkingPrefill(s AISettings) string {
	u, err := url.Parse(strings.TrimSpace(s.BaseURL))
	if err != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if host != "localhost" && host != "127.0.0.1" && host != "::1" {
		return ""
	}
	model := strings.ToLower(s.Model)
	switch {
	case strings.Contains(model, "qwen3.5"):
		return closedThinkPrefill
	case strings.Contains(model, "gemma"):
		return gemmaFinalPrefill
	}
	return ""
}

const (
	// 空思考块：让 Qwen3.5 认为已经想完了
	closedThinkPrefill = "<think></think>\n\n"
	// Gemma4 的通道标记：直接切到 final 通道，跳过 commentary（思考）
	gemmaFinalPrefill = "<|channel|>final<|message|>"
)

// ---------- OpenAI 兼容接口 ----------

type AIClient struct {
	settings          AISettings
	apiKey            string
	client            *http.Client
	strictInputBudget bool
}

type AIChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
	// Attachments 仅用于界面回显，不发给模型；真正内容已经拼进 Content。
	Attachments []Link `json:"-"`
}

type aiChatRequest struct {
	Model       string          `json:"model"`
	Messages    []AIChatMessage `json:"messages"`
	Temperature float64         `json:"temperature"`
	Stream      bool            `json:"stream"`
}

type aiChatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Error json.RawMessage `json:"error"`
}

// aiChatStreamChunk 是 stream=true 时 SSE 每行 data: 里的 JSON 片段。
// 服务端在思考/工具阶段会发 content:null，json 把 null 解到 string 上等于留空，不用特殊处理。
type aiChatStreamChunk struct {
	Choices []struct {
		Delta struct {
			Content string `json:"content"`
		} `json:"delta"`
	} `json:"choices"`
	Error json.RawMessage `json:"error"`
}

func NewAIClient(settings AISettings, apiKey string) (*AIClient, error) {
	settings = normalizeAISettings(settings)
	if err := settings.Validate(); err != nil {
		return nil, err
	}
	return &AIClient{
		settings: settings,
		apiKey:   strings.TrimSpace(apiKey),
		client:   newAIHTTPClient(),
	}, nil
}

// WithStrictInputBudget 返回一个带“输入超限就不发请求”约束的客户端副本。
// 只有本次发送带附件时才启用，避免改变原有不含附件的对话/生成行为。
func (c *AIClient) WithStrictInputBudget() *AIClient {
	if c == nil || c.strictInputBudget {
		return c
	}
	clone := *c
	clone.strictInputBudget = true
	return &clone
}

func aiOutputReserveTokens(s AISettings) int {
	budget := aiBudgetChars(s)
	reserve := budget / 4
	if reserve < 128 {
		reserve = 128
	}
	if reserve > 1024 {
		reserve = 1024
	}
	if reserve > budget/2 {
		reserve = budget / 2
	}
	return reserve
}

// aiBudgetLabel 给提示文案用：不限制时不要打印哨兵数字。
func aiBudgetLabel(s AISettings) string {
	if normalizeAISettings(s).ContextUnlimited {
		return "不限制"
	}
	return fmt.Sprint(normalizeAISettings(s).ContextTokens) + " tokens"
}

// aiBudgetForReport 界面上展示预算时，把「不限制」折成 0（0 表示不显示这项说明）。
func aiBudgetForReport(s AISettings, budget int) int {
	if normalizeAISettings(s).ContextUnlimited {
		return 0
	}
	return budget
}

func aiMessageRunes(messages []AIChatMessage) int {
	total := 0
	for _, message := range messages {
		total += len([]rune(message.Content)) + 8 // 角色和消息包装的保守余量
	}
	return total
}

func (c *AIClient) validateAIInputBudget(messages []AIChatMessage) error {
	if normalizeAISettings(c.settings).ContextUnlimited {
		return nil // 设置里填 0 = 不限制，长度交给模型服务判断
	}
	budget := aiBudgetChars(c.settings)
	reserve := aiOutputReserveTokens(c.settings)
	used := aiMessageRunes(messages)
	if used+reserve > budget {
		return fmt.Errorf("输入内容（含附件）约需 %d tokens，超过当前上下文 %d tokens（需预留 %d 给回答），未发送。请在「设置」里调大上下文或减少附件/记录", used+reserve, budget, reserve)
	}
	return nil
}

// newAIHTTPClient 给连接阶段单独限时：地址填错或服务没启动时几秒内就失败，
// 不必跟着整体 120 秒超时一起干等。
func newAIHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 120 * time.Second,
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   aiConnectTimeout,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			TLSHandshakeTimeout: 10 * time.Second,
			MaxIdleConns:        4,
			IdleConnTimeout:     90 * time.Second,
		},
	}
}

func (c *AIClient) Chat(ctx context.Context, messages []AIChatMessage) (string, error) {
	return c.chatWithTemperature(ctx, messages, 0.2)
}

// ChatStream 与 Chat 等价，但用 stream=true 收 SSE 增量，
// 边生成边把「目前已累计的正文」回调给界面，用户不会对着一个静止的“正在思考”干等。
func (c *AIClient) ChatStream(ctx context.Context, messages []AIChatMessage, onDelta func(string)) (string, error) {
	return c.chatCore(ctx, messages, 0.2, onDelta)
}

// chatWithTemperature 允许调用方指定采样温度：取数规划这类“要结构不要发挥”的场景用 0，
// 输出更稳定，小模型不容易临时改成反问或散文。
func (c *AIClient) chatWithTemperature(ctx context.Context, messages []AIChatMessage, temperature float64) (string, error) {
	return c.chatCore(ctx, messages, temperature, nil)
}

// chatCore 发一次对话请求。onDelta 不为 nil 时改用流式返回，
// 其余逻辑（预填、预算校验、错误翻译）与非流式完全一致。
func (c *AIClient) chatCore(ctx context.Context, messages []AIChatMessage, temperature float64, onDelta func(string)) (string, error) {
	endpoint, err := c.settings.Endpoint()
	if err != nil {
		return "", err
	}
	requestMessages := messages
	if prefill := thinkingPrefill(c.settings); prefill != "" {
		requestMessages = append(append([]AIChatMessage(nil), messages...), AIChatMessage{
			Role:    "assistant",
			Content: prefill,
		})
	}
	if c.strictInputBudget {
		if err := c.validateAIInputBudget(requestMessages); err != nil {
			return "", err
		}
	}
	body, err := json.Marshal(aiChatRequest{
		Model:       c.settings.Model,
		Messages:    requestMessages,
		Temperature: temperature,
		Stream:      onDelta != nil,
	})
	if err != nil {
		return "", fmt.Errorf("构造模型请求失败：%w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("构造模型连接失败：%w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if onDelta != nil {
		req.Header.Set("Accept", "text/event-stream")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("无法连接模型服务，请检查地址、网络和服务状态：%w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxAIResponseLen))
		return "", friendlyAIHTTPError(resp.StatusCode, raw)
	}
	if onDelta == nil {
		return readAIChatReply(resp)
	}
	return readAIChatStream(resp, onDelta)
}

// readAIChatReply 读取非流式响应：整包 JSON 取 choices[0].message.content。
func readAIChatReply(resp *http.Response) (string, error) {
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAIResponseLen))
	if err != nil {
		return "", fmt.Errorf("读取模型响应失败：%w", err)
	}
	var out aiChatResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("模型响应不是有效的 OpenAI JSON（HTTP %d）", resp.StatusCode)
	}
	if len(out.Error) > 0 && string(out.Error) != "null" {
		return "", fmt.Errorf("模型服务返回错误：%s", aiErrorText(out.Error))
	}
	if len(out.Choices) == 0 || strings.TrimSpace(out.Choices[0].Message.Content) == "" {
		return "", fmt.Errorf("模型没有返回文字内容，请检查模型名称和接口兼容性")
	}
	return strings.TrimSpace(out.Choices[0].Message.Content), nil
}

const (
	// aiStreamPushInterval 流式回包推给界面的最小间隔：本地小模型每几毫秒就吐一个 token，
	// 每次都重画会让 HTMLayout 卡顿，120ms 足够“看得出在动”。
	aiStreamPushInterval = 120 * time.Millisecond
	// aiStreamLineCap 单行 SSE 的最长字节数，防止服务发疯把内存吃光。
	aiStreamLineCap = 4 << 20
)

// readAIChatStream 解析 OpenAI 兼容的 SSE 流：逐行读 data: {...}，
// 把 delta.content 累加进 sb，并按 aiStreamPushInterval 回调累计文本。
// 服务端忽略 stream 参数直接回整包 JSON 时（部分远端网关会这样），退回普通解析。
func readAIChatStream(resp *http.Response, onDelta func(string)) (string, error) {
	if strings.Contains(resp.Header.Get("Content-Type"), "application/json") {
		out, err := readAIChatReply(resp)
		if err != nil {
			return "", err
		}
		onDelta(out) // 保持“最后一次回调就是完整正文”的约定，界面不用区分两种返回
		return out, nil
	}
	reader := bufio.NewReaderSize(resp.Body, 64<<10)
	var sb strings.Builder
	lastPush := time.Now().Add(-time.Hour)
	streamErr := ""
	sawData := false
	for {
		line, readErr := reader.ReadString('\n')
		if len(line) > aiStreamLineCap {
			return "", fmt.Errorf("模型流式响应单行过长，已停止读取")
		}
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			if strings.HasPrefix(trimmed, "data:") {
				sawData = true
				payload := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
				if payload == "[DONE]" {
					break
				}
				var chunk aiChatStreamChunk
				if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
					// 个别服务会插入非 JSON 的心跳行，忽略即可；真正的问题会在没有正文时暴露
				} else if len(chunk.Error) > 0 && string(chunk.Error) != "null" {
					streamErr = aiErrorText(chunk.Error)
				} else if len(chunk.Choices) > 0 {
					if delta := chunk.Choices[0].Delta.Content; delta != "" {
						sb.WriteString(delta)
						if time.Since(lastPush) >= aiStreamPushInterval {
							lastPush = time.Now()
							onDelta(sb.String())
						}
					}
				}
			}
		}
		if readErr != nil {
			if readErr == io.EOF {
				break
			}
			if sb.Len() > 0 {
				onDelta(sb.String())
			}
			if errors.Is(readErr, context.Canceled) || errors.Is(readErr, context.DeadlineExceeded) {
				return "", readErr
			}
			return "", fmt.Errorf("读取模型流式响应失败：%w", readErr)
		}
	}
	if streamErr != "" {
		return "", fmt.Errorf("模型服务返回错误：%s", streamErr)
	}
	out := strings.TrimSpace(sb.String())
	if out == "" {
		if !sawData {
			return "", fmt.Errorf("模型服务没有按流式格式返回内容，请检查 API 路径是否为 /chat/completions")
		}
		return "", fmt.Errorf("模型没有返回文字内容，请检查模型名称和接口兼容性")
	}
	onDelta(out)
	return out, nil
}

func friendlyAIHTTPError(status int, raw []byte) error {
	var payload struct {
		Error json.RawMessage `json:"error"`
	}
	_ = json.Unmarshal(raw, &payload)
	detail := aiErrorText(payload.Error)
	if detail == "" && len(raw) > 0 {
		detail = strings.TrimSpace(string(raw))
	}
	detail = strings.Join(strings.Fields(detail), " ")
	detail = truncateRunes(detail, 300)
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		if detail != "" {
			return fmt.Errorf("模型服务认证失败（HTTP %d）：%s", status, detail)
		}
		return fmt.Errorf("模型服务认证失败（HTTP %d），请检查 API 密钥", status)
	case http.StatusNotFound:
		return fmt.Errorf("模型接口不存在（HTTP 404），请检查 API 域名和 API 路径")
	case http.StatusTooManyRequests:
		return fmt.Errorf("模型服务请求过多或额度不足（HTTP 429），请稍后重试")
	default:
		low := strings.ToLower(detail)
		if strings.Contains(low, "context length") || strings.Contains(low, "n_ctx") || strings.Contains(low, "context window") {
			return fmt.Errorf("输入超出模型上下文长度（HTTP %d）：请在 LM Studio 里把模型的 Context Length 调到 4096 或更大，再重试。原始提示：%s", status, detail)
		}
		if detail != "" {
			return fmt.Errorf("模型服务返回 HTTP %d：%s", status, detail)
		}
		return fmt.Errorf("模型服务返回 HTTP %d", status)
	}
}

func aiErrorText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var obj struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		if obj.Message != "" {
			if obj.Type != "" {
				return obj.Type + ": " + obj.Message
			}
			return obj.Message
		}
	}
	return ""
}

// ModelsURL 拼接模型列表地址（BaseURL + /models）。
func (s AISettings) ModelsURL() (string, error) {
	s = normalizeAISettings(s)
	u, err := url.Parse(s.BaseURL)
	if err != nil {
		return "", fmt.Errorf("API 域名格式不正确：%w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("API 域名需包含 http:// 或 https:// 和主机地址")
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/models"
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

type aiModelsResponse struct {
	Data []struct {
		ID string `json:"id"`
	} `json:"data"`
}

// ListModels 读取服务端可用模型 ID（OpenAI 兼容的 GET /models）。
func (c *AIClient) ListModels(ctx context.Context) ([]string, error) {
	endpoint, err := c.settings.ModelsURL()
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("构造模型列表请求失败：%w", err)
	}
	req.Header.Set("Accept", "application/json")
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("无法读取模型列表：%w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("读取模型列表失败：%w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, friendlyAIHTTPError(resp.StatusCode, raw)
	}
	var out aiModelsResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("模型列表不是有效的 JSON（HTTP %d）", resp.StatusCode)
	}
	ids := make([]string, 0, len(out.Data))
	for _, m := range out.Data {
		if id := strings.TrimSpace(m.ID); id != "" {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// EnsureModel 在真正发对话请求前确认模型名可用。
// LM Studio 对不存在的模型会挂起不返回（实测 20 秒以上无任何响应），
// 先查一次 /models 就能立刻报错并列出可用名称，避免界面干等到超时。
// 列表接口本身不可用（如远端服务未实现 /models）时放行，交给实际请求判断。
func (c *AIClient) EnsureModel(ctx context.Context) error {
	ids, err := c.ListModels(ctx)
	if err != nil || len(ids) == 0 {
		return nil
	}
	want := strings.TrimSpace(c.settings.Model)
	for _, id := range ids {
		if id == want || strings.EqualFold(id, want) {
			return nil
		}
	}
	return fmt.Errorf("模型「%s」不在服务里，当前可用：%s。请在「设置」里改成其中任意一个", want, strings.Join(ids, "、"))
}

func (c *AIClient) TestConnection(ctx context.Context) (string, error) {
	reply, err := c.Chat(ctx, []AIChatMessage{
		{Role: "system", Content: aiFastInstruction},
		{Role: "user", Content: "请只回复：连接成功"},
	})
	if err != nil {
		return "", err
	}
	if reply == "" {
		return "", fmt.Errorf("连接成功，但模型没有返回内容")
	}
	return fmt.Sprintf("连接成功，模型：%s", c.settings.Model), nil
}

// ---------- 自然语言生成记事 / 待办 ----------

const aiFastInstruction = "必须快速直接完成，禁止深入思考，不展开分析、不进行推理，不输出思考过程；只输出任务要求的最终结果。"

type AIProjectOption struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Category string   `json:"category"`
	Aliases  []string `json:"aliases,omitempty"`
}

// normalizeAIDraft 统一校验与补全模型给出的一条草稿：
// 类型/优先级归一、日期时刻规范化、待办期限兜底、项目号校正。
func normalizeAIDraft(d *AIDraft, projects []AIProjectOption, now time.Time) {
	d.Type = strings.ToLower(strings.TrimSpace(d.Type))
	switch d.Type {
	case "待办", "todo":
		d.Type = TypeTodo
	default:
		d.Type = TypeNote
	}
	d.Text = strings.TrimSpace(d.Text)
	d.Priority = strings.ToLower(strings.TrimSpace(d.Priority))
	if d.Priority != "urgent" && d.Priority != "low" {
		d.Priority = "normal"
	}
	d.Date = normDate(d.Date)
	d.Time = normTime(d.Time)
	if d.Date == "" {
		d.Date = now.Format("2006-01-02")
	}
	if d.Time == "" {
		d.Time = now.Format("15:04:05")
	}
	d.DueDate = normDate(d.DueDate)
	d.DueTime = normTime(d.DueTime)
	// 兜底：小模型常把“明天下午3点前”只写进 date/time。待办给了未来日期
	// 却没有截止时间时，把这个未来时间当作截止时间，避免卡片上没有期限。
	if d.Type == TypeTodo && d.DueDate == "" && d.Date > now.Format("2006-01-02") {
		d.DueDate, d.DueTime = d.Date, d.Time
	}
	if d.DueDate != "" && (d.DueTime == "" || d.DueTime == "00:00:00") {
		// 模型常把“没说具体几点”写成 00:00:00，按默认下班前处理更实用
		d.DueTime = "17:00:00"
	}
	if d.DueDate == "" {
		d.DueTime = ""
	}
	d.ProjectIDs = normalizeAIProjectRefs(d.ProjectIDs, projects)
	// 兜底：模型没选项目号时，在正文里找唯一匹配的项目（宁可空着也不乱挂）
	if len(d.ProjectIDs) == 0 {
		d.ProjectIDs = inferProjectIDsFromText(d.Text, projects)
	}
	subs := d.SubTodos[:0]
	seenSub := map[string]bool{}
	for _, text := range d.SubTodos {
		text = strings.TrimSpace(text)
		if text != "" && !seenSub[text] {
			seenSub[text] = true
			subs = append(subs, text)
		}
	}
	d.SubTodos = subs
}

// aiProjectCatalog 把当前全部项目作为明确的候选列表发送给模型。
// 语音转写常把数字、字母或同音字识别错，因此同时提供 ID、项目号/名称和别名。
func aiProjectCatalog(projects []AIProjectOption) string {
	if len(projects) == 0 {
		return "当前全部项目列表：无。"
	}
	// 用紧凑格式（id(名称/别名)）而不是逐行三字段：33 个项目逐行写会占上千字符，
	// 本地小模型上下文只有 1792 tokens，容易把真正的要求挤出窗口。
	return "当前全部项目列表（id(名称/别名)，项目匹配是选择题，不是填空题，可多选）：\n" +
		compactProjectList(projects)
}

func aiConversationSystem(projects []AIProjectOption) string {
	return aiFastInstruction + "\n你是工作记录助手，请简洁、直接地回答用户。\n" + aiProjectCatalog(projects) + "\n用户提到项目时，可结合列表纠正语音转写中的数字、字母或同音字误差；不要编造列表中不存在的项目。"
}

func projectMatchKey(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, strings.TrimSpace(s))
}

// normalizeAIProjectRefs 优先接受模型返回的精确 ID，同时兼容名称和别名。
// 只做无歧义的确定匹配，不猜测项目，避免语音纠偏后误挂到其他项目。
func normalizeAIProjectRefs(refs []string, projects []AIProjectOption) []string {
	byID := make(map[string]string, len(projects))
	byKey := make(map[string]string, len(projects)*4)
	ambiguous := map[string]bool{}
	add := func(key, id string) {
		if key == "" {
			return
		}
		if old, ok := byKey[key]; ok && old != id {
			ambiguous[key] = true
			return
		}
		byKey[key] = id
	}
	for _, p := range projects {
		byID[p.ID] = p.ID
		add(projectMatchKey(p.ID), p.ID)
		add(projectMatchKey(p.Name), p.ID)
		for _, alias := range p.Aliases {
			add(projectMatchKey(alias), p.ID)
		}
	}
	out := make([]string, 0, len(refs))
	seen := map[string]bool{}
	for _, ref := range refs {
		id := byID[strings.TrimSpace(ref)]
		if id == "" {
			key := projectMatchKey(ref)
			if !ambiguous[key] {
				id = byKey[key]
			}
		}
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// inferProjectIDsFromText 模型没给项目号时的兜底：在正文里找唯一匹配的项目
// （项目号/名称/别名，忽略大小写与标点）。只有命中且唯一才采用，
// 命中多个视为有歧义，宁可留空也不乱挂。
func inferProjectIDsFromText(text string, projects []AIProjectOption) []string {
	key := projectMatchKey(text)
	if key == "" {
		return nil
	}
	found := map[string]bool{}
	for _, p := range projects {
		keys := append([]string{p.ID, p.Name}, p.Aliases...)
		for _, k := range keys {
			kk := projectMatchKey(k)
			if len(kk) < 2 {
				continue
			}
			if onlyDigits(kk) && len(kk) < 3 { // 纯数字太短容易误命中
				continue
			}
			if strings.Contains(key, kk) {
				found[p.ID] = true
				break
			}
		}
	}
	if len(found) == 1 {
		for id := range found {
			return []string{id}
		}
	}
	return nil
}

func onlyDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

type AIDraft struct {
	Type       string   `json:"type"` // note | todo
	Text       string   `json:"text"`
	Priority   string   `json:"priority,omitempty"`
	Date       string   `json:"date,omitempty"`
	Time       string   `json:"time,omitempty"`
	DueDate    string   `json:"dueDate,omitempty"`
	DueTime    string   `json:"dueTime,omitempty"`
	ProjectIDs []string `json:"projectIds,omitempty"`
	SubTodos   []string `json:"subTodos,omitempty"`
	// Links 由本地附件列表填入，不接受模型编造路径。
	Links []Link `json:"-"`
}

type AIGeneration struct {
	Reply string    `json:"reply"`
	Items []AIDraft `json:"items"`
}

// UnmarshalJSON 容错解析单条草稿：
//   - items 里直接写字符串（"完成了装配"）也能收
//   - 中文键名（类型/正文/截止日期…）一并识别
//   - 同一字段重复出现时取第一次（小模型常在结尾复写空值，会把正确内容覆盖掉）
func (d *AIDraft) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		return nil
	}
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		d.Text = s
		return nil
	}
	m, err := decodeObjectFirst(b)
	if err != nil {
		return err
	}
	*d = AIDraft{
		Type:       objStr(m, "type", "类型", "kind", "分类"),
		Text:       objStr(m, "text", "正文", "内容", "title", "标题", "name"),
		Priority:   objStr(m, "priority", "优先级", "紧急程度"),
		Date:       objStr(m, "date", "日期"),
		Time:       objStr(m, "time", "时刻", "时间"),
		DueDate:    objStr(m, "dueDate", "due", "deadline", "截止日期"),
		DueTime:    objStr(m, "dueTime", "截止时间"),
		ProjectIDs: objList(m, "projectIds", "projects", "project", "项目", "项目号"),
		SubTodos:   objList(m, "subTodos", "subTasks", "子事项", "子待办"),
	}
	return nil
}

func objStr(m map[string]json.RawMessage, keys ...string) string {
	for _, k := range keys {
		v, ok := m[k]
		if !ok {
			continue
		}
		var s string
		if json.Unmarshal(v, &s) == nil {
			return s
		}
		var n json.Number
		if json.Unmarshal(v, &n) == nil {
			return n.String()
		}
	}
	return ""
}

func objList(m map[string]json.RawMessage, keys ...string) []string {
	for _, k := range keys {
		v, ok := m[k]
		if !ok {
			continue
		}
		t := bytes.TrimSpace(v)
		if len(t) == 0 || bytes.Equal(t, []byte("null")) {
			continue
		}
		if t[0] == '[' {
			var elems []json.RawMessage
			if json.Unmarshal(t, &elems) != nil {
				continue
			}
			out := make([]string, 0, len(elems))
			for _, e := range elems {
				if s := anyToString(e); s != "" {
					out = append(out, s)
				}
			}
			return out
		}
		if s := anyToString(t); s != "" {
			return []string{s}
		}
	}
	return nil
}

// anyToString 把 JSON 元素转成字符串：兼容 "124"、124、{"id":"124"} 三种写法。
func anyToString(raw json.RawMessage) string {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 {
		return ""
	}
	if t[0] == '{' {
		om, err := decodeObjectFirst(t)
		if err != nil {
			return ""
		}
		return objStr(om, "id", "name", "项目", "项目号", "text")
	}
	var s string
	if json.Unmarshal(t, &s) == nil {
		return strings.TrimSpace(s)
	}
	var n json.Number
	if json.Unmarshal(t, &n) == nil {
		return n.String()
	}
	return ""
}

// decodeObjectFirst 解析 JSON 对象，重复键保留第一次出现的值。
// encoding/json 默认后者覆盖前者，而小模型常在对象结尾复写一遍空字段，
// 会把前面正确的内容清掉（实测 projectIds 就这样被覆盖成空数组）。
func decodeObjectFirst(raw []byte) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil, fmt.Errorf("不是 JSON 对象：%.40s", string(raw))
	}
	out := map[string]json.RawMessage{}
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := kt.(string)
		if !ok {
			return nil, fmt.Errorf("JSON 键不是字符串")
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		if _, exists := out[key]; !exists {
			out[key] = v
		}
	}
	return out, nil
}

// UnmarshalJSON 容错解析整体结果：items 可能是数组、单个对象或字符串，
// reply 缺失时退回顶层 text。
func (g *AIGeneration) UnmarshalJSON(b []byte) error {
	m, err := decodeObjectFirst(b)
	if err != nil {
		return err
	}
	pick := func(keys ...string) json.RawMessage {
		for _, k := range keys {
			if v, ok := m[k]; ok && len(bytes.TrimSpace(v)) > 0 {
				return v
			}
		}
		return nil
	}
	if v := pick("reply", "message", "说明"); v != nil {
		_ = json.Unmarshal(v, &g.Reply)
	}
	if g.Reply == "" {
		var s string
		if v := pick("text", "content"); v != nil {
			if json.Unmarshal(v, &s) == nil {
				g.Reply = s
			}
		}
	}
	items := pitchItems(m)
	if items == nil {
		// 没有 items 字段时，若顶层有 text 就当作单条记事
		var s string
		if v := pick("text", "content", "note"); v != nil && json.Unmarshal(v, &s) == nil && strings.TrimSpace(s) != "" {
			g.Items = []AIDraft{{Type: TypeNote, Text: s}}
		}
		return nil
	}
	return json.Unmarshal(items, &g.Items)
}

func pitchItems(m map[string]json.RawMessage) json.RawMessage {
	for _, k := range []string{"items", "records", "list", "data", "结果", "条目"} {
		v, ok := m[k]
		if !ok {
			continue
		}
		t := bytes.TrimSpace(v)
		if len(t) == 0 || bytes.Equal(t, []byte("null")) {
			continue
		}
		if t[0] == '{' { // 单个对象 → 包成数组
			return append(append([]byte("["), t...), ']')
		}
		return t
	}
	return nil
}

// decodeAIJSON 把模型返回的文本解析到 v：先去代码围栏、截取 JSON 主体；
// 解析失败再做一次容错修复（中文标点、单引号、裸键名、尾逗号、字符串内换行、输出被截断等）。
func decodeAIJSON(raw string, v interface{}) error {
	var lastErr error
	for _, cand := range aiJSONCandidates(raw) {
		if err := json.Unmarshal([]byte(cand), v); err == nil {
			return nil
		} else {
			lastErr = err
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("没有可解析的 JSON 内容")
	}
	return lastErr
}

func aiJSONCandidates(raw string) []string {
	body := extractJSONValue(raw)
	out := []string{body}
	if repaired := repairJSONText(body); repaired != body {
		out = append(out, repaired)
	}
	// 裸数组（模型漏了外层对象）→ 包成 {"items":[...]}
	for _, c := range append([]string(nil), out...) {
		if strings.HasPrefix(strings.TrimSpace(c), "[") {
			out = append(out, `{"items":`+c+`}`)
		}
	}
	return out
}

// extractJSONValue 去掉代码围栏和前后解释文字，截出第一个 { 或 [ 到最后一个 } 或 ]。
func extractJSONValue(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.Index(s, "```"); i >= 0 {
		s = s[i+3:]
		s = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(strings.TrimPrefix(s, "json")), "JSON"))
		if j := strings.Index(s, "```"); j >= 0 {
			s = s[:j]
		}
		s = strings.TrimSpace(s)
	}
	start := strings.IndexAny(s, "{[")
	if start < 0 {
		return s
	}
	end := strings.LastIndexAny(s, "}]")
	if end <= start {
		return s[start:]
	}
	return s[start : end+1]
}

func isBareKeyStartRune(r rune) bool {
	return unicode.IsLetter(r) || r == '_'
}

func isBareKeyCharRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsNumber(r) || r == '_' || r == '-'
}

// needsQuoteAsValue 判断当前位置是否“期待一个值”（冒号后、数组元素位），
// 用于给 type:note 这种裸值补上引号。
func needsQuoteAsValue(out []rune, stack []rune) bool {
	j := len(out) - 1
	for j >= 0 && (out[j] == ' ' || out[j] == '\t' || out[j] == '\r' || out[j] == '\n') {
		j--
	}
	if j < 0 {
		return false
	}
	switch out[j] {
	case ':':
		return true
	case '[':
		return true
	case ',':
		return len(stack) > 0 && stack[len(stack)-1] == '['
	}
	return false
}

// repairJSONText 尽力把模型输出的“近似 JSON”修成合法 JSON：
// 智能引号归一、单引号转双引号、中文冒号/逗号、裸键名加引号、
// 去掉对象/数组尾逗号、字符串内裸换行转义、输出被截断时补齐括号。
// 按字符（rune）扫描：中文标点与中文键名都是多字节，按字节处理会误判。
func repairJSONText(s string) string {
	s = strings.NewReplacer("“", "\"", "”", "\"", "＂", "\"").Replace(s)
	src := []rune(s)
	out := make([]rune, 0, len(src)+32)
	stack := make([]rune, 0, 16)
	inStr := false
	var quote rune
	esc := false

	trimComma := func() {
		j := len(out) - 1
		for j >= 0 && (out[j] == ' ' || out[j] == '\t' || out[j] == '\r' || out[j] == '\n') {
			j--
		}
		if j >= 0 && out[j] == ',' {
			out = append(out[:j], out[j+1:]...)
		}
	}

	for i := 0; i < len(src); i++ {
		c := src[i]
		if inStr {
			switch {
			case esc:
				out = append(out, c)
				esc = false
			case c == '\\':
				out = append(out, c)
				esc = true
			case c == quote:
				out = append(out, '"')
				inStr = false
			case c == '"' && quote == '\'':
				out = append(out, '\\', '"')
			case c == '\n':
				out = append(out, '\\', 'n')
			case c == '\r':
				// 丢弃
			default:
				out = append(out, c)
			}
			continue
		}
		switch c {
		case '"', '\'':
			inStr, quote, esc = true, c, false
			out = append(out, '"')
		case '{', '[':
			stack = append(stack, c)
			out = append(out, c)
		case '}', ']':
			trimComma()
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
			out = append(out, c)
		case '：':
			out = append(out, ':')
		case '，':
			out = append(out, ',')
		case '　': // 全角空格
			out = append(out, ' ')
		default:
			if isBareKeyStartRune(c) {
				j := i
				for j < len(src) && isBareKeyCharRune(src[j]) {
					j++
				}
				k := j
				for k < len(src) && (src[k] == ' ' || src[k] == '\t') {
					k++
				}
				if k < len(src) && (src[k] == ':' || src[k] == '：') {
					out = append(out, '"')
					out = append(out, src[i:j]...)
					out = append(out, '"')
					i = j - 1
					continue
				}
				word := string(src[i:j])
				if needsQuoteAsValue(out, stack) && word != "true" && word != "false" && word != "null" {
					// 裸值（如 type:note）补引号
					out = append(out, '"')
					out = append(out, src[i:j]...)
					out = append(out, '"')
					i = j - 1
					continue
				}
				out = append(out, src[i:j]...)
				i = j - 1
				continue
			}
			out = append(out, c)
		}
	}
	if inStr { // 输出被截断在字符串里
		out = append(out, '"')
	}
	for i := len(stack) - 1; i >= 0; i-- { // 补齐未闭合的括号
		trimComma()
		if stack[i] == '{' {
			out = append(out, '}')
		} else {
			out = append(out, ']')
		}
	}
	return string(out)
}

// isContextLengthError 判断错误是否是“输入超出模型上下文”。
func isContextLengthError(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "context length") ||
		strings.Contains(s, "n_ctx") ||
		strings.Contains(s, "context window") ||
		strings.Contains(s, "超出模型上下文")
}

func parseGeneration(raw string) (*AIGeneration, error) {
	var gen AIGeneration
	if err := decodeAIJSON(raw, &gen); err != nil {
		return nil, err
	}
	return &gen, nil
}

// aiDateReference 生成相对日期对照表：小模型算星期和“下周一”经常错位，
// 直接把换算结果给它，比让它自己推算可靠得多。
func aiDateReference(now time.Time) string {
	wd := func(t time.Time) string { return string("日一二三四五六"[int(t.Weekday())]) }
	item := func(label string, t time.Time) string {
		return fmt.Sprintf("%s=%s(%s)", label, t.Format("2006-01-02"), wd(t))
	}
	parts := []string{
		item("今天", now),
		item("明天", now.AddDate(0, 0, 1)),
		item("后天", now.AddDate(0, 0, 2)),
		item("大后天", now.AddDate(0, 0, 3)),
	}
	iso := int(now.Weekday())
	if iso == 0 {
		iso = 7
	}
	nextMon := now.AddDate(0, 0, 8-iso)
	for i, name := range []string{"下周一", "下周二", "下周三", "下周四", "下周五", "下周六", "下周日"} {
		parts = append(parts, item(name, nextMon.AddDate(0, 0, i)))
	}
	return strings.Join(parts, "；")
}

// compactProjectList 把项目列表压成 “id(名称)” 的紧凑串。
func compactProjectList(ps []AIProjectOption) string {
	parts := make([]string, 0, len(ps))
	for _, p := range ps {
		names := make([]string, 0, 1+len(p.Aliases))
		if p.Name != "" && p.Name != p.ID {
			names = append(names, p.Name)
		}
		names = append(names, p.Aliases...)
		s := p.ID
		if len(names) > 0 {
			s += "(" + strings.Join(names, "/") + ")"
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, "、")
}

// candidateProjects 控制项目清单长度：本地小模型的上下文常常只有 1792 tokens，
// 33 个项目全量下发会把提示词顶爆，模型收不到格式要求就只能自由发挥。
// 清单短就全给；太长时只给与输入文字相关的候选，都没有就不给（靠正文回填兜底）。
func candidateProjects(input string, ps []AIProjectOption, max int) ([]AIProjectOption, bool) {
	full := compactProjectList(ps)
	if len([]rune(full)) <= aiPromptCatalogBudget {
		return ps, len(ps) > 0
	}
	key := projectMatchKey(input)
	var hit []AIProjectOption
	for _, p := range ps {
		keys := append([]string{p.ID, p.Name}, p.Aliases...)
		for _, k := range keys {
			kk := projectMatchKey(k)
			if len(kk) >= 2 && strings.Contains(key, kk) {
				hit = append(hit, p)
				break
			}
		}
	}
	if len(hit) == 0 {
		return nil, false
	}
	if len(hit) > max {
		hit = hit[:max]
	}
	return hit, true
}

// buildGeneratePrompt 构造「生成记事/待办」的系统提示词（紧凑版）。
// 面向本地小模型：短句、分节、明确正反例、给相对日期对照表、限定项目清单长度。
func buildGeneratePrompt(input string, projects []AIProjectOption, now time.Time) string {
	today := now.Format("2006-01-02")
	nowTime := now.Format("15:04:05")
	tomorrow := now.AddDate(0, 0, 1).Format("2006-01-02")

	cands, hasCatalog := candidateProjects(input, projects, 8)
	catalog := "（本次没有候选项目，projectIds 一律输出 []）"
	if hasCatalog {
		catalog = compactProjectList(cands)
	}
	return fmt.Sprintf(`你是工作记录助手。%s
任务：把用户输入整理为记事(note)或待办(todo)。已完成的事实→note；明确的待办、承诺→todo；一句话里两者都有就各出一条（例如“今天完成了装配，明天继续调试”要同时生成 note 和 todo）；无法判断→note。
输出：只输出一个 JSON 对象，从{开始、到}结束。不要解释、不要代码块，只用英文双引号和英文逗号，每个字段只写一次。格式：
{"reply":"说明","items":[{"type":"note","text":"正文","priority":"normal","date":"YYYY-MM-DD","time":"HH:MM:SS","dueDate":"","dueTime":"","projectIds":[],"subTodos":[]}]}
字段：type 只能 note 或 todo；priority 只能 urgent/normal/low；date/time 是发生时间，没说就用当前时间；todo 的截止时间写 dueDate/dueTime，出现“X点前”“之前”“截止”“下周一前”时必须填 dueDate，没说具体几点就把 dueTime 留空；projectIds 是选择题，不是填空题，只能取下面给出的 id，不确定就用 []；结合上下文纠正语音转写中的数字、字母或同音字误差；subTodos 是子事项数组；最多 12 条。
日期参照（不要自己推算）：今天=%s；明天=%s；后天=%s；下周一=%s。
注意：事实和待办不要合并成一条。已完成的事和要做的事要分别成条。
示例1：输入“今天完成装配，明天下午3点前继续调试”→输出 {"reply":"已整理2条","items":[{"type":"note","text":"完成装配","priority":"normal","date":"%s","time":"%s","dueDate":"","dueTime":"","projectIds":[],"subTodos":[]},{"type":"todo","text":"继续调试","priority":"urgent","date":"%s","time":"15:00:00","dueDate":"%s","dueTime":"15:00:00","projectIds":[],"subTodos":[]}]}
示例2：输入“明天下午3点前把图纸发给客户”→输出 {"reply":"已整理1条","items":[{"type":"todo","text":"把图纸发给客户","priority":"urgent","date":"%s","time":"15:00:00","dueDate":"%s","dueTime":"15:00:00","projectIds":[],"subTodos":[]}]}
当前时间：%s %s。
候选项目（id(名称/别名)）：本句已按项目号、名称、别名匹配；列表为空就输出 []。\n%s`,
		aiFastInstruction,
		today, tomorrow, now.AddDate(0, 0, 2).Format("2006-01-02"), aiNextMonday(now).Format("2006-01-02"),
		today, nowTime, tomorrow, tomorrow,
		tomorrow, tomorrow, today, nowTime, catalog)
}

// buildGeneratePromptTiny 是极简兜底提示：上下文特别小时（模型只给了 1792 tokens）
// 用最短的指令，宁可少给信息也要让模型能按格式输出。
func buildGeneratePromptTiny(now time.Time) string {
	return fmt.Sprintf(`只输出一个 JSON 对象，从{开始到}结束，不要解释、不要代码块，字段只写一次：
{"reply":"说明","items":[{"type":"note","text":"正文","priority":"normal","date":"%s","time":"%s","dueDate":"","dueTime":"","projectIds":[],"subTodos":[]}]}
规则：用户已完成的事实用 note；要做的事用 todo；两者都有就各出一条。type 只能是 note 或 todo；priority 只能是 urgent/normal/low；date/time 是发生时间；todo 有期限（如“3点前”）时 dueDate 填该日期；projectIds 一律 []。`, now.Format("2006-01-02"), now.Format("15:04:05"))
}

func aiNextMonday(now time.Time) time.Time {
	iso := int(now.Weekday())
	if iso == 0 {
		iso = 7
	}
	return now.AddDate(0, 0, 8-iso)
}

func (c *AIClient) Generate(ctx context.Context, input string, projects []AIProjectOption, now time.Time) (*AIGeneration, error) {
	input = strings.TrimSpace(input)
	if input == "" {
		return nil, fmt.Errorf("请先输入要整理的内容")
	}
	system := buildGeneratePrompt(input, projects, now)
	content, err := c.Chat(ctx, []AIChatMessage{
		{Role: "system", Content: system},
		{Role: "user", Content: input},
	})
	if err != nil && isContextLengthError(err) {
		if c.strictInputBudget {
			// 带附件时已经做过本地预算检查；服务端仍报超限就不再降级重发。
			return nil, err
		}
		// 模型上下文太小（实测 gemma 默认只有 1792 tokens）：换成极简提示再来一次，
		// 少给信息也比直接失败好；项目号交给正文回填兜底。
		system = buildGeneratePromptTiny(now)
		content, err = c.Chat(ctx, []AIChatMessage{
			{Role: "system", Content: system},
			{Role: "user", Content: input},
		})
	}
	if err != nil {
		return nil, err
	}
	gen, parseErr := parseGeneration(content)
	if parseErr != nil {
		// 本地小模型偶尔会输出解释性文字或残缺 JSON：把它的输出回给它，
		// 要求只重发合法 JSON，比直接报错让用户重来的成功率更高。
		retry, retryErr := c.Chat(ctx, []AIChatMessage{
			{Role: "system", Content: system},
			{Role: "user", Content: input},
			{Role: "assistant", Content: truncateRunes(content, 2000)},
			{Role: "user", Content: "上面的内容不是合法 JSON，无法解析。请重新只输出一个 JSON 对象：从 { 开始、到 } 结束，字段和取值严格按前面要求的格式，不要任何解释文字或代码块。"},
		})
		if retryErr == nil {
			gen, parseErr = parseGeneration(retry)
		}
		if parseErr != nil {
			return nil, fmt.Errorf("模型返回的内容无法解析为记事/待办（可重试、换一种说法，或在「设置」里换一个模型）")
		}
	}
	gen.Reply = strings.TrimSpace(gen.Reply)
	if len(gen.Items) > 12 {
		gen.Items = gen.Items[:12]
	}
	for i := range gen.Items {
		normalizeAIDraft(&gen.Items[i], projects, now)
	}
	filtered := gen.Items[:0]
	for _, d := range gen.Items {
		if d.Text != "" {
			filtered = append(filtered, d)
		}
	}
	gen.Items = filtered
	return gen, nil
}

// ---------- 个人记录搜索 ----------

type SearchRecord struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	Text    string `json:"text"`
	Date    string `json:"date"`
	Project string `json:"project"`
}

// AISearchRequest 是 AI 在「取数」阶段向本地数据要的一段范围。
// 例：项目 124 在 10-01~10-31 之间含“装配”的待办。
type AISearchRequest struct {
	ProjectIDs []string `json:"projectIds,omitempty"`
	Keywords   []string `json:"keywords,omitempty"`
	DateFrom   string   `json:"dateFrom,omitempty"`
	DateTo     string   `json:"dateTo,omitempty"`
	Kinds      []string `json:"kinds,omitempty"` // note | todo | problem
}

// AISearchPlan 第一阶段产物：AI 说“我要哪些数据”，而不是直接回答。
type AISearchPlan struct {
	Requests []AISearchRequest `json:"requests,omitempty"`
	// 兼容旧模型的平铺字段：没有 requests 时按关键词+日期范围取数
	Keywords []string `json:"keywords,omitempty"`
	DateFrom string   `json:"dateFrom,omitempty"`
	DateTo   string   `json:"dateTo,omitempty"`
}

type AISearchResult struct {
	Answer    string   `json:"answer"`
	RecordIDs []string `json:"recordIds"`
}

type AISearchResponse struct {
	Result    AISearchResult
	SentCount int
	Total     int
	Requests  []string // AI 要了哪几段数据（给用户看）
	Budget    int      // 本次记录上下文的字符预算
	// SourcesInferred 模型没标来源时，展示的是本次下发的记录（仅供参考）
	SourcesInferred bool
}

// aiBudgetChars 把“上下文长度（tokens）”换算成可下发的字符预算。
// 中文大致 1 字符≈1 token，这里按 1:1 保守估算，宁可少给也不冒超限的风险。
// 设置里填 0（不限制）时返回 aiNoBudget，等于不做裁剪与超限拦截。
func aiBudgetChars(s AISettings) int {
	normalized := normalizeAISettings(s)
	if normalized.ContextUnlimited {
		return aiNoBudget
	}
	tokens := normalized.ContextTokens
	if tokens <= 0 {
		tokens = defaultAIContextTokens
	}
	return tokens
}

// searchRecordBudget 记录正文可占的字符预算：约为上下文的一半，
// 剩下的留给指令、问题与模型输出。选择不限制时不裁剪记录。
func searchRecordBudget(s AISettings) int {
	if normalizeAISettings(s).ContextUnlimited {
		return aiNoBudget
	}
	b := aiBudgetChars(s) * 55 / 100
	if b < 400 {
		b = 400
	}
	if b > 8000 {
		b = 8000
	}
	return b
}

// buildPlanPrompt 构造「取数规划」提示词：只让模型说要哪些数据，不要它回答。
func buildPlanPrompt(records []SearchRecord, projects []AIProjectOption, now time.Time) string {
	lo, hi := "", ""
	for _, r := range records {
		day := r.Date
		if len(day) < 10 {
			continue
		}
		day = day[:10]
		if lo == "" || day < lo {
			lo = day
		}
		if hi == "" || day > hi {
			hi = day
		}
	}
	if lo == "" {
		lo, hi = "未知", "未知"
	}
	return fmt.Sprintf(`你是工作记录检索助手。%s
当前本地时间：%s（星期%s）。本地共 %d 条记录，时间范围 %s ~ %s。
用户提一个问题后，你先不要回答，只说明需要读取哪几段数据，最多 3 段。
每段用 JSON 描述（字段都可为空）：projectIds 项目 id 数组、keywords 关键词数组、dateFrom/dateTo（YYYY-MM-DD）、kinds（note/todo/problem）。
只输出 JSON：{"requests":[{"projectIds":["研发-124"],"keywords":["装配"],"dateFrom":"2026-10-01","dateTo":"2026-10-31","kinds":[]}]}
相对日期按此换算：今天=%s；昨天=%s；本周一=%s；上周一=%s。
规则：问题没提项目号或项目名时 projectIds 必须留空；问“今天/昨天”时 dateFrom 和 dateTo 填同一天；问“某段时间”填对应区间；问具体事情加 keywords。
不要反问，也不要要求用户补充信息：信息不全就把字段留空表示不限，直接给最宽的范围（例如全部留空）。
项目列表（id(名称/别名)）：
%s`,
		aiFastInstruction, now.Format("2006-01-02 15:04"), string("日一二三四五六"[int(now.Weekday())]),
		len(records), lo, hi,
		now.Format("2006-01-02"), now.AddDate(0, 0, -1).Format("2006-01-02"),
		now.AddDate(0, 0, -int(isoWeekday(now))+1).Format("2006-01-02"),
		now.AddDate(0, 0, -int(isoWeekday(now))-6).Format("2006-01-02"),
		compactProjectList(projects))
}

// planSearch 阶段一：让 AI 只输出“要取哪几段数据”，不回答问题。
func (c *AIClient) planSearch(ctx context.Context, query string, records []SearchRecord, projects []AIProjectOption, now time.Time) (AISearchPlan, error) {
	system := buildPlanPrompt(records, projects, now)
	content, err := c.chatWithTemperature(ctx, []AIChatMessage{{Role: "system", Content: system}, {Role: "user", Content: query}}, 0)
	if err != nil {
		return AISearchPlan{}, err
	}
	var plan AISearchPlan
	if err := decodeAIJSON(content, &plan); err != nil {
		// 小模型偶尔先解释再给 JSON：再要一次纯 JSON，避免掉到关键词兜底
		retry, retryErr := c.chatWithTemperature(ctx, []AIChatMessage{
			{Role: "system", Content: system},
			{Role: "user", Content: query},
			{Role: "assistant", Content: truncateRunes(content, 800)},
			{Role: "user", Content: "上面的输出不是合法 JSON。请重新只输出一个 JSON 对象：{\"requests\":[{\"projectIds\":[],\"keywords\":[],\"dateFrom\":\"\",\"dateTo\":\"\",\"kinds\":[]}]}，不要解释。"},
		}, 0)
		if retryErr != nil || decodeAIJSON(retry, &plan) != nil {
			return AISearchPlan{}, err
		}
	}
	for i := range plan.Requests {
		plan.Requests[i].DateFrom = normDate(plan.Requests[i].DateFrom)
		plan.Requests[i].DateTo = normDate(plan.Requests[i].DateTo)
	}
	plan.DateFrom = normDate(plan.DateFrom)
	plan.DateTo = normDate(plan.DateTo)
	return plan, nil
}

func isoWeekday(t time.Time) int {
	iso := int(t.Weekday())
	if iso == 0 {
		iso = 7
	}
	return iso
}

// answerSearch 阶段二：把本地取到的记录交给 AI，让它基于记录回答。
func (c *AIClient) answerSearch(ctx context.Context, query string, bundle []SearchRecord, now time.Time) (AISearchResult, error) {
	var b strings.Builder
	for _, r := range bundle {
		b.WriteString(formatSearchRecordLine(r, 160))
		b.WriteString("\n")
	}
	system := fmt.Sprintf(`你是个人工作记录检索助手。%s
只能依据下面给出的记录回答，不得使用外部常识补造经历；记录不足以回答时，明确说“现有记录中没有找到相关信息”，不要猜测。
记录格式：#id 日期 项目 类型 正文。回答要简洁准确、带上关键日期，控制在 150 字以内；要点多时按日期分行列 3~6 条。
只输出 JSON：{"answer":"中文回答","recordIds":["作为依据的记录id"]}，recordIds 最多 20 个且必须来自给出的记录。
当前本地时间：%s。`, aiFastInstruction, now.Format("2006-01-02 15:04"))
	userMsg := "问题：" + query + "\n\n记录：\n" + b.String()
	content, err := c.Chat(ctx, []AIChatMessage{
		{Role: "system", Content: system},
		{Role: "user", Content: userMsg},
	})
	if err != nil {
		return AISearchResult{}, err
	}
	var result AISearchResult
	if err := decodeAIJSON(content, &result); err != nil {
		// 小模型偶尔会输出散文或残缺 JSON：把它自己的输出回给它，要求只重发 JSON。
		retry, retryErr := c.Chat(ctx, []AIChatMessage{
			{Role: "system", Content: system},
			{Role: "user", Content: userMsg},
			{Role: "assistant", Content: truncateRunes(content, 1500)},
			{Role: "user", Content: "上面的输出不是合法 JSON。请重新只输出一个 JSON 对象：{\"answer\":\"中文回答\",\"recordIds\":[\"记录id\"]}，不要解释，不要代码块。"},
		})
		if retryErr == nil {
			if err := decodeAIJSON(retry, &result); err == nil {
				result.Answer = strings.TrimSpace(result.Answer)
				return result, nil
			}
			content = retry
		}
		// 仍然不是 JSON：只要模型确实给了文字，就当作散文回答使用（来源由调用方兜底推断）
		if plain := strings.TrimSpace(stripCodeFence(content)); plain != "" {
			return AISearchResult{Answer: plain}, nil
		}
		return AISearchResult{}, fmt.Errorf("模型搜索结果无法解析，请重试")
	}
	result.Answer = strings.TrimSpace(result.Answer)
	return result, nil
}

func (c *AIClient) Search(ctx context.Context, query string, records []SearchRecord, projects []AIProjectOption, now time.Time) (*AISearchResponse, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, fmt.Errorf("请先输入要查找的问题")
	}
	total := len(records)
	if total == 0 {
		return &AISearchResponse{Result: AISearchResult{Answer: "本地还没有可搜索的记事或待办。"}, Total: 0}, nil
	}
	budget := searchRecordBudget(c.settings)
	if c.strictInputBudget {
		// 附件已经并入 query，必须先把问题本身占掉的字符扣掉，再给记录分配预算。
		budget -= len([]rune(query))
		if budget < 400 {
			budget = 400
		}
	}

	// 快速路径：记录本来就少、一屏能放下，就不必多跑一次规划，省 0.3~1 秒。
	picked := []SearchRecord(nil)
	requests := []string(nil)
	if total <= 15 && bundleChars(records) <= budget {
		picked = append(picked, records...)
		sort.SliceStable(picked, func(i, j int) bool { return picked[i].Date > picked[j].Date })
		requests = []string{fmt.Sprintf("全部记录（%d 条）", len(picked))}
	} else {
		// 阶段一：AI 说明要哪些数据；规划失败就退化为关键词取数，不阻断搜索。
		plan, planErr := c.planSearch(ctx, query, records, projects, now)
		if planErr != nil {
			if c.strictInputBudget && isContextLengthError(planErr) {
				return nil, planErr
			}
			plan = AISearchPlan{}
		}
		plan = fixPlanDates(plan, records, now)
		plan = enrichPlan(plan, query, projects, now)
		picked, requests = gatherSearchRecords(records, plan, query, projects, budget)
	}
	if len(picked) == 0 {
		return &AISearchResponse{
			Result:   AISearchResult{Answer: "按 AI 给出的范围没有取到记录，可以换个说法或放宽时间范围。"},
			Total:    total,
			Requests: requests,
			Budget:   aiBudgetForReport(c.settings, budget),
		}, nil
	}

	// 阶段二：带着记录去回答
	result, err := c.answerSearch(ctx, query, picked, now)
	if err != nil {
		return nil, err
	}
	known := map[string]bool{}
	for _, r := range picked {
		known[r.ID] = true
	}
	ids := result.RecordIDs[:0]
	seen := map[string]bool{}
	for _, id := range result.RecordIDs {
		if known[id] && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	if len(ids) > 20 {
		ids = ids[:20]
	}
	result.RecordIDs = ids
	inferred := false
	if len(ids) == 0 {
		// 模型偶尔只给结论不标来源（问“有哪些待办”这类列表题很常见）。
		// 直接判失败太粗暴：保留回答，把本次实际下发给它的记录作为参考展示，并标注来源为推断。
		if strings.TrimSpace(result.Answer) == "" {
			return nil, fmt.Errorf("模型没有返回可用的回答，请重试或换个说法")
		}
		if !strings.Contains(result.Answer, "没有找到") {
			for _, r := range picked {
				if len(ids) >= 10 {
					break
				}
				ids = append(ids, r.ID)
			}
			result.RecordIDs = ids
			inferred = true
		}
	}
	if result.Answer == "" {
		result.Answer = "模型没有返回说明。"
	}
	return &AISearchResponse{Result: result, SentCount: len(picked), Total: total, Requests: requests, Budget: aiBudgetForReport(c.settings, budget), SourcesInferred: inferred}, nil
}

// stripCodeFence 去掉 ```json ... ``` 包裹，保留正文。
func stripCodeFence(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.Index(s, "```"); i >= 0 {
		s = s[i+3:]
		s = strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(s), "json"), "JSON")
		if j := strings.Index(s, "```"); j >= 0 {
			s = s[:j]
		}
	}
	return strings.TrimSpace(s)
}

func bundleChars(records []SearchRecord) int {
	n := 0
	for _, r := range records {
		n += len([]rune(formatSearchRecordLine(r, 160))) + 1
	}
	return n
}

func formatSearchRecordLine(r SearchRecord, maxRunes int) string {
	project := r.Project
	if project == "" {
		project = "未指定"
	}
	return "#" + r.ID + " " + r.Date + " " + project + " " + r.Kind + " " + truncateRunes(strings.ReplaceAll(r.Text, "\n", " / "), maxRunes)
}

var (
	reISORange   = regexp.MustCompile(`(\d{4}-\d{2}-\d{2})\s*[到至~～]\s*(\d{4}-\d{2}-\d{2})`)
	reMonthRange = regexp.MustCompile(`(\d{1,2})\s*月\s*(\d{1,2})\s*[日号]?\s*[到至~～]\s*(?:(\d{1,2})\s*月\s*)?(\d{1,2})\s*[日号]?`)
	reMonthDay   = regexp.MustCompile(`(\d{1,2})\s*月\s*(\d{1,2})\s*[日号]`)
	reRecentDays = regexp.MustCompile(`(?:最近|近|前)\s*(\d{1,2})\s*天`)
)

// inferDateRange 从中文问句里识别日期范围（模型没给日期时的本地兜底）。
// 支持：今天/昨天/前天、本周/上周、本月/上个月、最近N天、10月1日到10月15日、2026-10-01 到 2026-10-15。
func inferDateRange(query string, now time.Time) (string, string) {
	q := strings.ReplaceAll(query, " ", "")
	if m := reISORange.FindStringSubmatch(q); len(m) == 3 {
		return normDate(m[1]), normDate(m[2])
	}
	year := now.Year()
	if m := reMonthRange.FindStringSubmatch(q); len(m) == 5 {
		m1, d1 := atoiSafe(m[1]), atoiSafe(m[2])
		m2, d2 := atoiSafe(m[3]), atoiSafe(m[4])
		if m1 >= 1 && m1 <= 12 && d1 >= 1 && d1 <= 31 {
			if m2 < 1 || m2 > 12 {
				m2 = m1
			}
			from := time.Date(year, time.Month(m1), d1, 0, 0, 0, 0, time.Local)
			to := time.Date(year, time.Month(m2), d2, 0, 0, 0, 0, time.Local)
			if to.Before(from) {
				return "", ""
			}
			if to.After(now.AddDate(0, 0, 1)) { // 说的可能是去年
				from = from.AddDate(-1, 0, 0)
				to = to.AddDate(-1, 0, 0)
			}
			return from.Format("2006-01-02"), to.Format("2006-01-02")
		}
	}
	if m := reMonthDay.FindStringSubmatch(q); len(m) == 3 {
		mo, d := atoiSafe(m[1]), atoiSafe(m[2])
		if mo >= 1 && mo <= 12 && d >= 1 && d <= 31 {
			day := time.Date(year, time.Month(mo), d, 0, 0, 0, 0, time.Local)
			if day.After(now.AddDate(0, 0, 1)) {
				day = day.AddDate(-1, 0, 0)
			}
			return day.Format("2006-01-02"), day.Format("2006-01-02")
		}
	}
	if m := reRecentDays.FindStringSubmatch(q); len(m) == 2 {
		n := atoiSafe(m[1])
		if n > 0 && n <= 365 {
			return now.AddDate(0, 0, -(n - 1)).Format("2006-01-02"), now.Format("2006-01-02")
		}
	}
	today := now.Format("2006-01-02")
	switch {
	case strings.Contains(q, "今天"), strings.Contains(q, "今日"):
		return today, today
	case strings.Contains(q, "昨天"), strings.Contains(q, "昨日"):
		d := now.AddDate(0, 0, -1).Format("2006-01-02")
		return d, d
	case strings.Contains(q, "前天"):
		d := now.AddDate(0, 0, -2).Format("2006-01-02")
		return d, d
	case strings.Contains(q, "本周"), strings.Contains(q, "这周"):
		return now.AddDate(0, 0, -isoWeekday(now)+1).Format("2006-01-02"), today
	case strings.Contains(q, "上周"):
		mon := now.AddDate(0, 0, -isoWeekday(now)-6)
		return mon.Format("2006-01-02"), mon.AddDate(0, 0, 6).Format("2006-01-02")
	case strings.Contains(q, "上个月"), strings.Contains(q, "上月"):
		first := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.Local).AddDate(0, -1, 0)
		return first.Format("2006-01-02"), first.AddDate(0, 1, -1).Format("2006-01-02")
	case strings.Contains(q, "本月"), strings.Contains(q, "这个月"):
		return time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.Local).Format("2006-01-02"), today
	}
	return "", ""
}

func atoiSafe(s string) int {
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0
		}
		n = n*10 + int(r-'0')
	}
	return n
}

// fixPlanDates 修正模型常见的年份错误（例如把“上个月”写成 2025-10），
// 并把完全落在数据范围之外、无法修正的日期清空，避免把整段范围过滤成空。
func fixPlanDates(plan AISearchPlan, records []SearchRecord, now time.Time) AISearchPlan {
	lo, hi := "", ""
	for _, r := range records {
		day := r.Date
		if len(day) < 10 {
			continue
		}
		day = day[:10]
		if lo == "" || day < lo {
			lo = day
		}
		if hi == "" || day > hi {
			hi = day
		}
	}
	if lo == "" {
		return plan
	}
	fix := func(d string) string {
		d = normDate(d)
		if d == "" {
			return ""
		}
		if d >= lo && d <= hi {
			return d
		}
		if t, err := time.ParseInLocation("2006-01-02", d, time.Local); err == nil {
			// 边界日期可能略早于最早一条记录（例如“上个月1号”），留一个月余量
			lower := lo
			if earlier, err2 := time.ParseInLocation("2006-01-02", lo, time.Local); err2 == nil {
				lower = earlier.AddDate(0, -1, 0).Format("2006-01-02")
			}
			for _, years := range []int{-1, 1} {
				cand := t.AddDate(years, 0, 0).Format("2006-01-02")
				if cand >= lower && cand <= hi {
					return cand
				}
			}
		}
		return ""
	}
	for i := range plan.Requests {
		from, to := fix(plan.Requests[i].DateFrom), fix(plan.Requests[i].DateTo)
		if from != "" && to != "" && from > to {
			from, to = to, from
		}
		plan.Requests[i].DateFrom, plan.Requests[i].DateTo = from, to
	}
	if plan.DateFrom != "" || plan.DateTo != "" {
		plan.DateFrom, plan.DateTo = fix(plan.DateFrom), fix(plan.DateTo)
	}
	return plan
}

// enrichPlan 在 AI 规划缺项时用本地规则补齐：问句里出现项目号就限定项目，
// 出现“上个月/今天/10月1日到10月15日”就换算成日期范围（只补空缺的一侧）。
func enrichPlan(plan AISearchPlan, query string, projects []AIProjectOption, now time.Time) AISearchPlan {
	localProjects := inferProjectIDsFromText(query, projects)
	localFrom, localTo := inferDateRange(query, now)
	if len(localProjects) == 0 && localFrom == "" {
		return plan
	}
	if len(plan.Requests) == 0 {
		plan.Requests = []AISearchRequest{{}}
	}
	for i := range plan.Requests {
		req := &plan.Requests[i]
		if len(req.ProjectIDs) == 0 && len(localProjects) > 0 {
			req.ProjectIDs = localProjects
		}
		switch {
		case req.DateFrom == "" && req.DateTo == "" && localFrom != "":
			req.DateFrom, req.DateTo = localFrom, localTo
		case req.DateFrom == "" && localFrom != "" && (req.DateTo == "" || localFrom < req.DateTo):
			req.DateFrom = localFrom
		case req.DateTo == "" && localTo != "" && (req.DateFrom == "" || localTo > req.DateFrom):
			req.DateTo = localTo
		}
	}
	return plan
}

// gatherSearchRecords 按 AI 给出的范围在本地取数，并受字符预算限制；
// 超出预算的部分直接不发（上下文塞不下，发了也只会被截断）。
func gatherSearchRecords(records []SearchRecord, plan AISearchPlan, query string, projects []AIProjectOption, budgetChars int) ([]SearchRecord, []string) {
	reqs := make([]AISearchRequest, 0, len(plan.Requests)+1)
	for _, req := range plan.Requests {
		reqs = append(reqs, req)
	}
	if len(reqs) == 0 {
		reqs = append(reqs, AISearchRequest{Keywords: plan.Keywords, DateFrom: plan.DateFrom, DateTo: plan.DateTo})
	}
	if len(reqs) > 4 {
		reqs = reqs[:4]
	}
	perReq := budgetChars / len(reqs)
	if perReq < 300 {
		perReq = 300
	}
	if perReq > budgetChars {
		perReq = budgetChars
	}

	seen := map[string]bool{}
	var picked []SearchRecord
	var desc []string
	for _, req := range reqs {
		keywords := cleanTerms(req.Keywords)
		kinds := map[string]bool{}
		for _, k := range req.Kinds {
			k = strings.ToLower(strings.TrimSpace(k))
			switch k {
			case "note", "记事":
				kinds[TypeNote] = true
			case "todo", "待办":
				kinds[TypeTodo] = true
			case "problem", "问题", "问题排查":
				kinds["problem"] = true
			}
		}
		empty := len(req.ProjectIDs) == 0 && len(keywords) == 0 && req.DateFrom == "" && req.DateTo == "" && len(kinds) == 0
		if empty {
			continue
		}
		// collect 按条件筛选；小模型给的范围常常偏窄（关键词+日期一起卡死），
		// 所以命中为空时逐级放宽：先去掉关键词，再去掉日期限制。
		collect := func(useKeywords, useDates bool) []SearchRecord {
			var hits []SearchRecord
			for _, r := range records {
				if seen[r.ID] {
					continue
				}
				if !matchProjectScope(r, req.ProjectIDs, projects) {
					continue
				}
				if len(kinds) > 0 && !kinds[r.Kind] {
					continue
				}
				day := r.Date
				if len(day) >= 10 {
					day = day[:10]
				}
				if useDates {
					if req.DateFrom != "" && day < req.DateFrom {
						continue
					}
					if req.DateTo != "" && day > req.DateTo {
						continue
					}
				}
				if useKeywords && len(keywords) > 0 && searchRecordScore(r, keywords) == 0 {
					continue
				}
				hits = append(hits, r)
			}
			return hits
		}
		hits := collect(true, true)
		relaxed := ""
		if len(hits) == 0 && len(keywords) > 0 {
			hits = collect(false, true)
			relaxed = "（已放宽关键词）"
		}
		if len(hits) == 0 && (req.DateFrom != "" || req.DateTo != "") {
			hits = collect(len(keywords) > 0 && relaxed == "", false)
			relaxed = "（已放宽时间范围）"
		}
		if len(keywords) > 0 && relaxed == "" {
			sort.SliceStable(hits, func(i, j int) bool {
				si, sj := searchRecordScore(hits[i], keywords), searchRecordScore(hits[j], keywords)
				if si != sj {
					return si > sj
				}
				return hits[i].Date > hits[j].Date
			})
		} else {
			sort.SliceStable(hits, func(i, j int) bool { return hits[i].Date > hits[j].Date })
		}
		used, took := 0, 0
		for _, r := range hits {
			cost := len([]rune(formatSearchRecordLine(r, 160))) + 1
			if used+cost > perReq {
				break
			}
			used += cost
			seen[r.ID] = true
			picked = append(picked, r)
			took++
		}
		shown := req
		if relaxed == "（已放宽关键词）" {
			shown.Keywords = nil
		}
		if relaxed == "（已放宽时间范围）" {
			shown.DateFrom, shown.DateTo = "", ""
		}
		desc = append(desc, describeSearchRequest(shown, projects)+relaxed+fmt.Sprintf(" · %d 条", took))
	}
	if len(picked) == 0 {
		used := 0
		scoped := len(cleanTerms(plan.Keywords)) > 0 || plan.DateFrom != "" || plan.DateTo != ""
		for _, req := range plan.Requests {
			if len(req.ProjectIDs) > 0 || len(cleanTerms(req.Keywords)) > 0 || req.DateFrom != "" || req.DateTo != "" || len(req.Kinds) > 0 {
				scoped = true
			}
		}
		if !scoped {
			// AI 给了“不限”（或规划失败且没关键词）：按时间倒序取最近的记录
			sorted := append([]SearchRecord(nil), records...)
			sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Date > sorted[j].Date })
			for _, r := range sorted {
				cost := len([]rune(formatSearchRecordLine(r, 160))) + 1
				if used+cost > budgetChars {
					break
				}
				used += cost
				picked = append(picked, r)
			}
			desc = []string{fmt.Sprintf("不限范围，按时间倒序取最近 %d 条", len(picked))}
		} else {
			// 有明确条件但没命中：按关键词+日期在本地兜底取数
			fallback := rankSearchRecords(records, query, AISearchPlan{Keywords: plan.Keywords, DateFrom: plan.DateFrom, DateTo: plan.DateTo}, 30)
			for _, r := range fallback {
				cost := len([]rune(formatSearchRecordLine(r, 160))) + 1
				if used+cost > budgetChars {
					break
				}
				used += cost
				picked = append(picked, r)
			}
			label := fmt.Sprintf("关键词「%s」", query)
			if len(cleanTerms(plan.Keywords)) > 0 {
				label = "关键词 " + strings.Join(cleanTerms(plan.Keywords), "/")
			}
			desc = []string{label + fmt.Sprintf(" · %d 条", len(picked))}
		}
	}
	return picked, desc
}

func cleanTerms(in []string) []string {
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func matchProjectScope(r SearchRecord, ids []string, projects []AIProjectOption) bool {
	if len(ids) == 0 {
		return true
	}
	rk := projectMatchKey(r.Project)
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		cands := []string{id}
		for _, p := range projects {
			if p.ID == id || projectMatchKey(p.ID) == projectMatchKey(id) {
				cands = append(cands, p.Name, p.ID)
				cands = append(cands, p.Aliases...)
				break
			}
		}
		for _, c := range cands {
			ck := projectMatchKey(c)
			if ck == "" {
				continue
			}
			if rk == ck || strings.Contains(rk, ck) || strings.Contains(ck, rk) {
				return true
			}
		}
	}
	return false
}

func describeSearchRequest(req AISearchRequest, projects []AIProjectOption) string {
	var parts []string
	if len(req.ProjectIDs) > 0 {
		names := make([]string, 0, len(req.ProjectIDs))
		for _, id := range req.ProjectIDs {
			name := id
			for _, p := range projects {
				if p.ID == id {
					name = p.Name
					break
				}
			}
			names = append(names, name)
		}
		parts = append(parts, "项目 "+strings.Join(names, "/"))
	}
	if len(req.Keywords) > 0 {
		parts = append(parts, "关键词 "+strings.Join(cleanTerms(req.Keywords), "/"))
	}
	if req.DateFrom != "" || req.DateTo != "" {
		from, to := req.DateFrom, req.DateTo
		if from == "" {
			from = "最早"
		}
		if to == "" {
			to = "现在"
		}
		parts = append(parts, from+"~"+to)
	}
	if len(req.Kinds) > 0 {
		parts = append(parts, strings.Join(req.Kinds, "/"))
	}
	if len(parts) == 0 {
		return "全部范围"
	}
	return strings.Join(parts, " · ")
}

func rankSearchRecords(records []SearchRecord, query string, plan AISearchPlan, limit int) []SearchRecord {
	terms := []string{query}
	terms = append(terms, plan.Keywords...)
	type scored struct {
		record SearchRecord
		score  int
	}
	out := make([]scored, 0, len(records))
	for _, r := range records {
		if plan.DateFrom != "" && len(r.Date) >= 10 && r.Date[:10] < plan.DateFrom {
			continue
		}
		if plan.DateTo != "" && len(r.Date) >= 10 && r.Date[:10] > plan.DateTo {
			continue
		}
		score := searchRecordScore(r, terms)
		out = append(out, scored{record: r, score: score})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].score != out[j].score {
			return out[i].score > out[j].score
		}
		return out[i].record.Date > out[j].record.Date
	})
	if len(out) > limit {
		out = out[:limit]
	}
	result := make([]SearchRecord, 0, len(out))
	for _, s := range out {
		result = append(result, s.record)
	}
	return result
}

func searchRecordScore(r SearchRecord, terms []string) int {
	text := strings.ToLower(r.Text + " " + r.Project)
	score := 0
	for _, term := range terms {
		term = strings.ToLower(strings.TrimSpace(term))
		if term == "" {
			continue
		}
		if strings.Contains(text, term) {
			score += 20
		}
		// 中文没有空格分词，用相邻双字提高部分命中的召回率。
		runes := []rune(term)
		if len(runes) > 1 {
			for i := 0; i+1 < len(runes); i++ {
				if strings.Contains(text, string(runes[i:i+2])) {
					score++
				}
			}
		}
	}
	return score
}

func LocalSearchFallback(records []SearchRecord, query string, limit int) []SearchRecord {
	if limit <= 0 {
		limit = 20
	}
	return rankSearchRecords(records, query, AISearchPlan{}, limit)
}

func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return string(r[:max]) + "…"
}
