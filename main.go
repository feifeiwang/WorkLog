package main

import (
	"context"
	_ "embed"
	"fmt"
	"html"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
	"unsafe"

	"gohl"
)

//go:embed ui.html
var uiHTML string

// ---------- 全局状态 ----------

type appState struct {
	data           *StoreData
	items          map[string][]Item // 项目 ID（文件基名）→ 该项目全部记录（"" = 未指定）
	probs          []Problem         // 问题排查（独立存储 问题排查/）
	gw             *gohl.Window
	filter         FilterState // 关键词 + 日期区间
	recentDays     int         // 记录流天数窗口（默认 defaultRecentDays，"加载更早" +5）
	editing        string      // 正在编辑的条目 ID（"" = 新增）
	draftLinks     []string    // 记事对话框暂存链接
	todoDraftLinks []string    // 待办对话框暂存链接
	noteCatID      string      // 记事对话框当前选中的分类 ID（"" = 全部分类）
	todoCatID      string      // 待办对话框当前选中的分类 ID
	probCatID      string      // 问题对话框当前选中的分类 ID
	noteProjIDs    []string    // 记事对话框选中的项目（可多选）
	todoProjIDs    []string    // 待办对话框选中的项目（可多选）
	probProjIDs    []string    // 问题对话框选中的项目（可多选）
	filterProjKW   string      // 顶部项目栏的项目名搜索关键词
	draftSubs      []SubTodo   // 待办对话框暂存子待办

	// 问题排查对话框
	editingProb    string          // 正在编辑的问题 ID（"" = 新增）
	probDraftLinks []string        // 问题对话框（档案）暂存链接
	probExpanded   map[string]bool // 展开中的问题卡片（默认折叠）
	lowOpen        bool            // 非紧急待办分组是否展开（默认 false = 收纳）

	// 纪实条目对话框
	logProbID     string // 目标问题 ID
	logEntryID    string // 正在编辑的纪实条目 ID（"" = 新增）
	logDraftLinks []string

	armedID        string // 两步确认删除中的条目
	armedEl        *gohl.Element
	armedTmr       int
	pendingRightID string // 右键按下待弹菜单的卡片 ID
	toastTmr       int    // 底部提示自动消失定时器

	// 程序化回填输入框时抑制 OnEditValueChanged 误触发自动弹候选面板
	suppressEdit bool

	// 子界面拖拉缩放（右下角把手）
	dlgDrag *dlgDragState
	// 项目管理界面正在编辑别名的项目 ID（"" = 无）
	editingAliasPID string

	// AI 助手：模型请求在后台 goroutine 执行，结果通过 channel 回主线程。
	aiMode        string
	aiMessages    []AIChatMessage
	aiPending     []AIDraft
	aiSearch      *AISearchResponse
	aiSummary     *AISummaryResponse
	aiRecords     map[string]SearchRecord
	aiNotice      string
	aiBusy        bool
	aiAttachments []string // 本次要随输入发送的文件/文件夹路径
	aiEvents      chan aiEvent
	aiPolling     bool
	aiRequestID   uint64
	// aiStreamText 流式对话目前已收到的正文（后台 goroutine 写入前先复制，只在主线程读取）。
	aiStreamText string
	// aiBusySince 本次等待模型的起点，用来在界面上显示“已等待 N 秒”。
	aiBusySince time.Time
	// aiTickActive 进度刷新定时器是否已在跑（避免叠加出多条刷新链）。
	aiTickActive bool
	// aiCancel 取消当前在途的模型请求（"停止"按钮 / 关闭对话框 / 退出时调用）。
	// 只在主线程读写；后台 goroutine 只调用它本身（context.CancelFunc 并发安全）。
	aiCancel context.CancelFunc

	// 窗口缩放兜底定时器的自愈状态：
	// lastW/lastH 上次看到的客户区尺寸；watchAlive 定时器最后一次跳动的时间；
	// watchRestart 上次重启定时器链的时间（防止重复重启叠加出多条链）
	lastW, lastH int
	watchAlive   time.Time
	watchRestart time.Time
}

// dlgDragState 子界面拖拉状态：mode="size" 拖右下角把手改宽高，
// mode="move" 拖标题栏改位置。两者共用同一个跟随光标的定时器循环。
type dlgDragState struct {
	kind           string // note/todo/proj/prob/log
	mode           string // "size" | "move"
	startX, startY int    // 按下时光标屏幕坐标
	startW, startH int    // 按下时对话框内容区尺寸（size 用）
	startL, startT int    // 按下时对话框 left/top（move 用）
}

// loadMoreStepDays 点一次「加载更早」多显示的自然日数
const loadMoreStepDays = 5

var app *appState

// 在声明 DPI 感知后读取主屏幕尺寸，避免高分屏下拿到虚拟化尺寸。
var screenWidth, screenHeight int

func main() {
	// gohl 会把每次定时器回调、资源加载等调试信息写到 stderr。从终端启动时
	// 这些行会铺满整个窗口，看起来像程序后面开了个黑框，默认丢弃；
	// 需要排查问题时用 WORKLOG_DEBUG=1 启动即可恢复输出。
	if os.Getenv("WORKLOG_DEBUG") == "" {
		log.SetOutput(io.Discard)
	}
	setProcessDPIAware() // 高分屏下保证布局像素与物理像素一致
	screenWidth, screenHeight = getSystemMetrics(0), getSystemMetrics(1)
	// 捕获主线程 ID（gohl init 已 LockOSThread，main 与窗口消息循环同线程）
	mainThreadID, _, _ = syscall.SyscallN(procGetCurrentThreadID.Addr())

	registerEmbeddedFont()

	d, err := loadData()
	if err != nil {
		fmt.Println("读取数据失败，使用空数据:", err)
		d = &StoreData{Version: 1, FilterProjectID: FilterAll, Categories: []Category{}}
	}

	app = &appState{
		data: d, items: map[string][]Item{}, recentDays: defaultRecentDays,
		probExpanded: map[string]bool{}, aiMode: "chat", aiEvents: make(chan aiEvent, 4),
		aiRecords: map[string]SearchRecord{},
	}
	// 分类与项目 = 同目录下的「分类-项目.json」文件；逐个读入记录
	for _, pid := range d.allProjectIDs() {
		app.items[pid] = loadProjectItems(pid)
	}
	// 问题排查 = 问题排查/分类-项目-问题名称.json
	app.probs = scanProblems(d.allProjectIDs())
	save() // 首次运行即落盘，让用户立刻看到数据文件位置

	initialW, initialH := normalizeWindowSize(d.WindowSize, screenWidth, screenHeight)
	w := gohl.NewWindow(gohl.WindowConfig{
		Title:        "工作记录",
		Width:        initialW,
		Height:       initialH,
		ClassName:    "WorkLogWnd",
		Frameless:    true,
		Resize:       true, // 可拖动边缘缩放，像资源管理器窗口
		Rounded:      true,
		CornerRadius: cornerRadius,
		Center:       true,
		MinWidth:     minWinW, // WM_GETMINMAXINFO：Windows 原生夹住拖动最小尺寸
		MinHeight:    minWinH,
	})

	app.gw = w

	// 窗口尺寸变化即时重绘（事件驱动，替代/补强定时器轮询）
	w.OnSizeCallback(onWindowSized)
	// 拖动松手后做一次全量重排（拖动过程中只重绘不测量，避免卡顿）
	w.OnSizeEndCallback(onWindowSizeEnd)

	w.OnCreateCallback(func() {
		setTopmost(uintptr(w.GetHwnd()), d.Topmost)
		refreshTopmostBtn()
		renderFilterPanel()
		renderList()
		// 窗口缩放后同步圆角区域 / 最小尺寸（gohl 只在创建时设置一次圆角）
		app.watchResize()
		// 开发自测钩子：WORKLOG_UI_TEST=filter|date|proj|note|todo|noteproj 启动即打开对应界面
		uiTestHook()
		debugLayout("startup")
	})

	w.OnMouseDown = func(elem *gohl.Element, params *gohl.MouseParams) bool {
		return onMouseDown(elem, params)
	}
	w.OnMouseUp = func(elem *gohl.Element, params *gohl.MouseParams) bool {
		return onMouseUp(elem, params)
	}
	w.OnKey = func(elem *gohl.Element, params *gohl.KeyParams) bool {
		return onAppKey(elem, params)
	}

	w.OnClick = func(elem *gohl.Element) {
		onClick(elem)
	}

	w.OnButtonStateChanged = func(elem *gohl.Element) {
		onCheckChanged(elem)
	}

	w.OnEditValueChanged = func(elem *gohl.Element) {
		if app.suppressEdit {
			return
		}
		id, ok := elem.Attr("id")
		if !ok {
			return
		}
		switch id {
		case "search-input":
			app.filter.Keyword = strings.TrimSpace(app.gw.GetElementValue("search-input"))
			app.recentDays = defaultRecentDays
			renderList()
		case "date-from", "date-to":
			// date 行为不支持 GET_TEXT_VALUE，必须走 Attr("value") 读取
			app.filter.DateFrom = sanitizeDate(inputValue("date-from"))
			app.filter.DateTo = sanitizeDate(inputValue("date-to"))
			app.recentDays = defaultRecentDays
			renderList()
		case "filter-search":
			// 项目栏搜索：只重绘列表部分，输入框本身不动，焦点不丢
			app.filterProjKW = strings.TrimSpace(app.gw.GetElementValue("filter-search"))
			renderFilterPanel()
		case "note-proj-input", "todo-proj-input", "prob-proj-input":
			// 项目号：仅当用户真正输入内容时才弹出候选面板（无需再点 ▼）；清空则收起
			kind := "note"
			if id == "todo-proj-input" {
				kind = "todo"
			} else if id == "prob-proj-input" {
				kind = "prob"
			}
			onProjInputChanged(kind)
		}
	}

	w.OnHyperlinkClick = func(elem *gohl.Element) {
		if href, ok := elem.Attr("href"); ok && href != "" {
			openPath(uintptr(w.GetHwnd()), href)
		}
	}

	// 托盘图标 + 隐藏消息窗口（须在主线程、Run 之前创建）
	initTray()

	// 乱码双保险：
	// 1) HTML 前加 UTF-8 BOM —— HTMLayout 无 BOM 时会按系统 ANSI 代码页（中文系统 GBK）解码
	// 2) 正文中文转 HTML 实体（纯 ASCII）—— 即使 BOM 被忽略也渲染正确
	w.SetHtml("\ufeff" + asciiSafeHTML(uiHTML)).Run()
}

// asciiSafeHTML 把 <style> 之外的非 ASCII 字符转为 HTML 实体，
// 避免 HTMLayout 按系统 ANSI 代码页解码 UTF-8 字节导致中文变问号。
func asciiSafeHTML(s string) string {
	var b strings.Builder
	b.Grow(len(s) * 2)
	inStyle := false
	for i := 0; i < len(s); {
		switch {
		case !inStyle && strings.HasPrefix(s[i:], "<style"):
			inStyle = true
			b.WriteString("<style")
			i += len("<style")
			continue
		case inStyle && strings.HasPrefix(s[i:], "</style>"):
			inStyle = false
			b.WriteString("</style>")
			i += len("</style>")
			continue
		}
		if inStyle {
			b.WriteByte(s[i])
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r < utf8.RuneSelf {
			b.WriteByte(byte(r))
		} else {
			// 用十进制实体：部分 HTML4 解析器不认十六进制 &#xNNNN;
			b.WriteString("&#")
			b.WriteString(strconv.Itoa(int(r)))
			b.WriteByte(';')
		}
		i += size
	}
	return b.String()
}

// ---------- 字体 ----------

var (
	procAddFontResource = syscall.NewLazyDLL("gdi32.dll").NewProc("AddFontResourceExW")
	fontRegistered      bool
)

func registerEmbeddedFont() {
	if fontRegistered {
		return
	}
	// 内嵌阿里巴巴普惠体已由 gohl 资源释放到 %APPDATA%/gohl，注册字体文件供 CSS 引用
	ttf := filepath.Join(gohl.GetResourcesDir(), "alibaba_puhui.ttf")
	p, err := syscall.UTF16PtrFromString(ttf)
	if err != nil {
		return
	}
	ret, _, _ := procAddFontResource.Call(uintptr(unsafe.Pointer(p)), 0x10, 0)
	if ret != 0 {
		fontRegistered = true
	}
}

// ---------- 保存 ----------

func save() {
	if err := saveData(app.data); err != nil {
		fmt.Println("保存失败:", err)
	}
}

// saveProject 把某个项目的记录写回其专属文件（分类-项目.json / 未指定.json）
func saveProject(pid string) {
	if err := saveProjectItems(pid, app.items[pid]); err != nil {
		fmt.Println("保存项目记录失败:", err)
	}
}

// rescanProjects 重新扫描 exe 同目录下的「分类-项目.json」文件：
// 文件消失 → 项目与记录一并移除（删除文件即删除项目）；新文件 → 读入。
// 问题排查目录同步重扫。
func rescanProjects() {
	app.data.Categories = scanCategories()
	for pid := range app.items {
		if pid == "" {
			continue
		}
		if _, _, ok := app.data.findProjectFull(pid); !ok {
			delete(app.items, pid)
		}
	}
	for _, pid := range app.data.allProjectIDs() {
		if _, ok := app.items[pid]; !ok {
			app.items[pid] = loadProjectItems(pid)
		}
	}
	app.probs = scanProblems(app.data.allProjectIDs())
	app.data.validateFilter()
	app.data.pruneAliasEntries() // 项目文件删除后清掉残留别名
}

// allRows 记事/待办 + 问题排查的统一列表
func (a *appState) allRows() []ListRow {
	var rows []ListRow
	for _, pid := range a.data.allProjectIDs() {
		for i := range a.items[pid] {
			it := a.items[pid][i]
			rows = append(rows, ListRow{Item: &it})
		}
	}
	for i := range a.probs {
		p := a.probs[i]
		rows = append(rows, ListRow{Prob: &p})
	}
	return rows
}

// findProb 按 ID 查问题（不存在返回 nil）
func (a *appState) findProb(id string) *Problem {
	for i := range a.probs {
		if a.probs[i].ID == id {
			return &a.probs[i]
		}
	}
	return nil
}

// allItems 汇总全部项目记录（含未指定）
func (a *appState) allItems() []Item {
	var out []Item
	for _, pid := range a.data.allProjectIDs() {
		out = append(out, a.items[pid]...)
	}
	return out
}

// findItemPos 按 ID 定位记录，返回（项目 ID, 下标）
func (a *appState) findItemPos(id string) (string, int) {
	for pid, its := range a.items {
		for i, it := range its {
			if it.ID == id {
				return pid, i
			}
		}
	}
	return "", -1
}

// ---------- 窗口缩放 ----------

// relayout 让 HTMLayout 按新的客户区尺寸重排（宽度/高度为弹性值时内容随之伸缩）
func relayout(hwnd uintptr) {
	if root := gohl.RootElement(uint32(hwnd)); root != nil {
		root.Update(true, true, true, true, true)
	}
}

// redrawNow 只强制立即重绘，不重新测量布局。
// HTMLayout 在 WM_SIZE 里已经重排完 DOM，这里仅补一次绘制，
// 避免拖拽缩放时每像素触发一次全量 MEASURE_DEEP 造成卡顿。
func redrawNow(hwnd uintptr) {
	if root := gohl.RootElement(uint32(hwnd)); root != nil {
		root.Update(false, false, false, false, true) // REDRAW_NOW
	}
}

// onWindowSized 由 gohl 的 WM_SIZE 事件驱动，窗口尺寸一变就立刻把新布局画出来
// （不再依赖 200ms 定时器轮询，轮询在拖动模态循环里可能滞后或断链，
// 表现为「UI 有时不跟着走」）。
func onWindowSized() {
	hwnd := uintptr(app.gw.GetHwnd())
	if hwnd == 0 {
		return
	}
	// 关键：先同步窗口形状。SetWindowRgn 设过之后系统会一直按那块区域裁剪窗口，
	// 拖动放大时新露出的客户区不在旧区域里，画了也看不见 —— 这就是
	// 「内容有时不跟随」的根因。以前只在 200ms 定时器里重设，拖动过程中
	// 定时器滞后就表现为一段一段地跳、或干脆不跟。
	syncWindowShape(hwnd)
	redrawNow(hwnd)
	// 双保险：让 Windows 立即投递一次 WM_PAINT
	procInvalidateRect.Call(hwnd, 0, 1)
	procUpdateWindow.Call(hwnd)
	fitVisibleDialog()
	repositionVisiblePanels()
	app.ensureResizeWatch()
}

// onWindowSizeEnd 拖动/缩放松手（WM_EXITSIZEMOVE）：做一次全量深度重排。
// 拖动过程中为省 CPU 只重绘不测量，松手后把弹性宽高的最终值补算一次，
// 保证不会出现「拖完某块内容停在旧尺寸」的残留。
func onWindowSizeEnd() {
	debugLayout("size-end")
	hwnd := uintptr(app.gw.GetHwnd())
	if hwnd == 0 {
		return
	}
	syncWindowShape(hwnd)
	relayout(hwnd)
	fitVisibleDialog()
	repositionVisiblePanels()
	procInvalidateRect.Call(hwnd, 0, 1)
	procUpdateWindow.Call(hwnd)
	rememberWindowSize()
}

// rememberWindowSize 保存最近一次手动缩放后的正常窗口客户区尺寸。
// 最大化/最小化时调用不会覆盖用户上次的正常尺寸。
func rememberWindowSize() {
	if app == nil || app.gw == nil || app.data == nil {
		return
	}
	hwnd := uintptr(app.gw.GetHwnd())
	if hwnd == 0 || isZoomed(hwnd) {
		return
	}
	w, h := getClientSize(hwnd)
	if w < minWinW || h < minWinH {
		return
	}
	if app.data.WindowSize != [2]int{w, h} {
		app.data.WindowSize = [2]int{w, h}
		save()
	}
}

// normalizeWindowSize 恢复用户保存的尺寸，同时防止旧配置或更换小屏后窗口超出工作区。
func normalizeWindowSize(saved [2]int, screenW, screenH int) (int, int) {
	w, h := saved[0], saved[1]
	if w <= 0 || h <= 0 {
		w, h = winW, winH
	}
	if w < minWinW {
		w = minWinW
	}
	if h < minWinH {
		h = minWinH
	}
	if screenW > 0 && w > screenW {
		w = screenW
	}
	if screenH > 0 && h > screenH {
		h = screenH
	}
	return w, h
}

// syncWindowShape 让窗口形状（圆角区域）立刻跟上当前客户区尺寸。
// 最大化时用直角（圆角区域会把四角切掉），还原后恢复圆角。
func syncWindowShape(hwnd uintptr) {
	if hwnd == 0 {
		return
	}
	if isZoomed(hwnd) {
		clearWindowRegion(hwnd)
		return
	}
	applyRoundedRegion(hwnd, cornerRadius)
}

// resizeWatchMS 兜底定时器间隔：即时重绘由 OnSizeCallback 驱动，这里只负责
// 补齐绕过事件的路径（最大化还原、外部改尺寸），200ms 太密、500ms 足够跟手。
const resizeWatchMS = 500

// watchResize 定时检查窗口尺寸：变化则重设圆角区域、全量重排、约束子界面。
// 注意 gohl 的 SetTimer 是一次性的，回调末尾要重新注册。
func (a *appState) watchResize() {
	hwnd := uintptr(a.gw.GetHwnd())
	a.lastW, a.lastH = 0, 0
	a.watchAlive = time.Now()
	var tick func()
	tick = func() {
		a.watchAlive = time.Now()
		w, h := getClientSize(hwnd)
		if w > 0 && h > 0 && (w != a.lastW || h != a.lastH) {
			first := a.lastW == 0
			a.lastW, a.lastH = w, h
			syncWindowShape(hwnd)
			if !first {
				relayout(hwnd) // 尺寸真变了才重排，避免启动时空重排
				fitVisibleDialog()
				repositionVisiblePanels()
			}
			debugLayout(fmt.Sprintf("resize %dx%d", w, h))
		}
		// 最小尺寸保护：太窄对话框会溢出（WM_GETMINMAXINFO 已夹住拖动，这里兜底
		// 处理最大化还原、外部改尺寸等绕过拖动限制的情况）
		if w > 0 && !isZoomed(hwnd) && (w < minWinW || h < minWinH) {
			nw, nh := w, h
			if nw < minWinW {
				nw = minWinW
			}
			if nh < minWinH {
				nh = minWinH
			}
			procSetWindowPos.Call(hwnd, 0, 0, 0, uintptr(nw), uintptr(nh), swpNoMoveNoZ)
		}
		a.gw.SetTimer(resizeWatchMS, tick)
	}
	a.gw.SetTimer(resizeWatchMS, tick)
}

// ensureResizeWatch 定时器链断了就重启（链断掉后圆角/重排兜底全失效，
// 表现为缩放后界面卡在半路）。靠 watchAlive 判断，且限制 2 秒最多重启一次，
// 避免旧链还活着时叠加出多条链。
func (a *appState) ensureResizeWatch() {
	if !a.watchAlive.IsZero() && time.Since(a.watchAlive) < 3*resizeWatchMS*time.Millisecond {
		return
	}
	if !a.watchRestart.IsZero() && time.Since(a.watchRestart) < 2*time.Second {
		return
	}
	a.watchRestart = time.Now()
	a.watchResize()
}

// debugLayout 排查拉伸问题用：WORKLOG_DEBUG_LAYOUT=1 时把关键区块的实际
// 布局盒尺寸追加写到 %TEMP%\worklog_layout.log（不依赖截图，锁屏也能看）
func debugLayout(tag string) {
	if os.Getenv("WORKLOG_DEBUG_LAYOUT") == "" {
		return
	}
	log := func(format string, args ...interface{}) {
		f, err := os.OpenFile(filepath.Join(os.TempDir(), "worklog_layout.log"),
			os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
		if err != nil {
			return
		}
		defer f.Close()
		fmt.Fprintf(f, format+"\n", args...)
	}
	log("=== %s ===", tag)
	for _, id := range []string{"app", "topbar", "list-wrap", "list", "bottombar", "filter-panel", "date-panel"} {
		el := app.gw.GetElementById(id)
		if el == nil {
			log("  #%s = <nil>", id)
			continue
		}
		cw, ch := el.ContentBoxSize()
		log("  #%s box=%dx%d", id, cw, ch)
	}
	// 顶栏逐个子元素盒子（排查「容器高度被某个子元素撑高」）
	if bar := app.gw.GetElementById("topbar"); bar != nil {
		for _, c := range bar.Select("*") {
			l, t, r, b := c.ContentViewBox()
			idv, _ := c.Attr("id")
			cls, _ := c.Attr("class")
			log("    topbar> <%s id=%s class=%q> box=%dx%d view=(%d,%d)-(%d,%d)",
				c.Type(), idv, cls, r-l, b-t, l, t, r, b)
		}
	}
	// 对话框：实际渲染位置（ContentViewBox = 视口坐标，可直接验证是否居中）
	dlgSaveBtn := map[string]string{
		"dlg-note": "note-save", "dlg-todo": "todo-save",
		"dlg-prob": "prob-save", "dlg-log": "log-save", "dlg-proj": "proj-close",
		"dlg-ai": "ai-close",
	}
	for _, id := range []string{"dlg-note", "dlg-todo", "dlg-prob", "dlg-log", "dlg-proj", "dlg-ai"} {
		if !panelVisible(app.gw.GetElementById(id + "-mask")) {
			continue
		}
		el := app.gw.GetElementById(id)
		if el == nil {
			continue
		}
		l, t, r, b := el.ContentViewBox()
		log("  #%s view=(%d,%d)-(%d,%d) size=%dx%d", id, l, t, r, b, r-l, b-t)
		// 内部溢出检查：保存/关闭按钮的底边不应超出对话框内容盒底边
		if act, ok := dlgSaveBtn[id]; ok {
			if btns := el.Select("[data-act=" + act + "]"); len(btns) > 0 {
				_, _, _, bb := btns[0].ContentViewBox()
				if bb > b+2 {
					log("  !! %s OVERFLOW: btn-bottom=%d > dlg-bottom=%d", id, bb, b)
				} else {
					log("  %s ok: btn-bottom=%d <= dlg-bottom=%d", id, bb, b)
				}
			}
		}
	}
	// AI 对话框内部关键区块：验证输入区、输出区和设置表单均在对话框内。
	cw, ch := getClientSize(uintptr(app.gw.GetHwnd()))
	if dialogVisible("ai") {
		for _, id := range []string{"ai-workspace", "ai-settings", "ai-input", "ai-send", "ai-input-hint", "ai-output", "ai-base-url", "ai-api-path", "ai-api-key", "ai-model", "ai-config-status", "ai-save-all-wrap"} {
			el := app.gw.GetElementById(id)
			if el == nil {
				continue
			}
			l, t, r, b := el.ContentViewBox()
			if id == "ai-settings" || id == "ai-workspace" {
				cls, _ := el.Attr("class")
				style, _ := el.Attr("style")
				log("  #%s raw class=%q style=%q box=%dx%d", id, cls, style, r-l, b-t)
			}
			if r <= l || b <= t {
				continue
			}
			_, _, _, db := app.gw.GetElementById("dlg-ai").ContentViewBox()
			fit := "OK"
			if l < 0 || t < 0 || r > cw || b > db+2 {
				fit = "OVERFLOW"
			}
			log("  #%s box=%dx%d view=(%d,%d)-(%d,%d) -> %s", id, r-l, b-t, l, t, r, b, fit)
		}
	}
	// 主正文输入框尺寸（验证默认显示行数/伸缩是否合理）
	for _, pair := range [][2]string{
		{"dlg-note-mask", "note-text"}, {"dlg-todo-mask", "todo-text"},
		{"dlg-prob-mask", "prob-profile"}, {"dlg-log-mask", "log-text"},
	} {
		if !panelVisible(app.gw.GetElementById(pair[0])) {
			continue
		}
		if ta := app.gw.GetElementById(pair[1]); ta != nil {
			l, t, r, b := ta.ContentViewBox()
			log("  #%s box=%dx%d view-y=%d..%d", pair[1], r-l, b-t, t, b)
		}
	}
	// 子界面是否完整落在客户区内 + 底栏（取消/保存）是否可见
	for _, kind := range dlgKinds {
		if !dialogVisible(kind) {
			continue
		}
		l, t := dlgPos(kind)
		ow, oh := dialogOuterSize(kind)
		fit := "OK"
		if l < 0 || t < 0 || l+ow > cw || t+oh > ch {
			fit = fmt.Sprintf("NOFIT client=%dx%d", cw, ch)
		}
		log("  dlg-%s pos=(%d,%d) outer=%dx%d right=%d bottom=%d -> %s", kind, l, t, ow, oh, l+ow, t+oh, fit)
		if foot := app.gw.GetElementById("dlg-" + kind).Select(".dlg-foot"); len(foot) > 0 {
			_, ft, _, fb := foot[0].ContentViewBox()
			_, _, _, db := app.gw.GetElementById("dlg-" + kind).ContentViewBox()
			if fb > db+2 {
				log("  !! dlg-%s FOOT OVERFLOW: foot-bottom=%d > dlg-bottom=%d", kind, fb, db)
			} else {
				log("  dlg-%s foot ok: foot=(%d..%d) dlg-bottom=%d", kind, ft, fb, db)
			}
		}
	}
	// 项目号下拉面板：可见性 + 选项数 + 提示条 + 已选 chips（验证下拉交互逻辑）
	for _, kind := range []string{"note", "todo", "prob"} {
		if !panelVisible(app.gw.GetElementById("dlg-" + kind + "-mask")) {
			continue
		}
		p := app.gw.GetElementById(kind + "-proj-panel")
		if p == nil {
			continue
		}
		head := ""
		if hs := p.Select(".dd-head"); len(hs) > 0 {
			head = strings.Join(strings.Fields(hs[0].Text()), " ")
		}
		chips := ""
		if sel := app.gw.GetElementById(kind + "-proj-sel"); sel != nil {
			chips = strings.Join(strings.Fields(sel.Text()), " ")
		}
		log("  #%s-proj-panel visible=%v items=%d head=%q sel=%q",
			kind, panelVisible(p), len(p.Select("[data-act=proj-pick]")), head, chips)
	}
	// 顶部面板：实际渲染位置（验证是否贴在按钮下方且不出界）
	for id := range panelAnchors {
		el := app.gw.GetElementById(id)
		if el == nil || !panelVisible(el) {
			continue
		}
		l, t, r, b := el.ContentViewBox()
		log("  #%s view=(%d,%d)-(%d,%d)", id, l, t, r, b)
	}
	// 列表结构：待办网格 / 天分组分割线 / 加载更早
	if list := app.gw.GetElementById("list"); list != nil {
		heads := list.Select(".zone-head")
		rows := list.Select(".todo-row")
		seps := list.Select(".day-sep-txt")
		more := list.Select(".load-more")
		log("  list: zone-head=%d todo-row=%d day-sep=%d load-more=%d",
			len(heads), len(rows), len(seps), len(more))
		for _, h := range heads {
			log("    zone-head = %s", h.Text())
		}
		for i, s := range seps {
			if i >= 8 {
				break
			}
			log("    day-sep[%d] = %s", i, s.Text())
		}
		for i, row := range rows {
			if n := len(row.Select(".todo-cell")); n != 2 {
				log("    !! todo-row[%d] cells=%d (want 2)", i, n)
			}
		}
		for _, b := range more {
			log("    load-more = %s", b.Text())
		}
	}
	if root := gohl.RootElement(app.gw.GetHwnd()); root != nil {
		rw, rh := root.ContentBoxSize()
		log("  root box=%dx%d", rw, rh)
	}
}

const (
	// 窗口默认/最小尺寸（v3.6 整体精简：字号与控件各小一号，窗口也相应收窄收矮）。
	// 最小尺寸要能完整放下最窄的子界面（440px 内容宽 + 边框 + 8px 边距 ≈ 470）。
	winW    = 540
	winH    = 700
	minWinW = 468
	minWinH = 480
	// cornerRadius 圆角半径：frameless 窗口靠 SetWindowRgn 裁圆角，尺寸一变必须重设
	cornerRadius = 12
	// dlgMargin 子界面与窗口边缘保留的最小间距
	dlgMargin = 8
)

// sanitizeDate 过滤非法读值并规范化日期（空/非法 → ""）
func sanitizeDate(v string) string {
	return normDate(v)
}

// isAllDigits 全为数字
func isAllDigits(s string) bool {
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

// normDate 把用户输入的日期规范成 2006-01-02。
// 支持：2026-10-25 / 2026/10/25 / 2026.10.25 / 2026年10月25日 / 2026-1-5 / 20261025
// 无法识别返回 ""。
func normDate(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	s = strings.NewReplacer("/", "-", ".", "-", "年", "-", "月", "-", "日", "").Replace(s)
	s = strings.TrimSpace(s)
	if len(s) == 8 && isAllDigits(s) {
		s = s[:4] + "-" + s[4:6] + "-" + s[6:]
	}
	parts := strings.Split(s, "-")
	if len(parts) == 3 {
		y, m, d := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1]), strings.TrimSpace(parts[2])
		if len(m) == 1 {
			m = "0" + m
		}
		if len(d) == 1 {
			d = "0" + d
		}
		out := y + "-" + m + "-" + d
		if _, err := time.ParseInLocation("2006-01-02", out, time.Local); err == nil {
			return out
		}
	}
	return ""
}

// normTime 把用户输入的时刻规范成 HH:MM:SS。支持：17:00 / 17:00:00 / 1700 / 9:5
// 无法识别返回 ""。
func normTime(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if len(s) == 4 && isAllDigits(s) {
		s = s[:2] + ":" + s[2:]
	}
	switch strings.Count(s, ":") {
	case 0:
		return ""
	case 1:
		s += ":00"
	}
	parts := strings.Split(s, ":")
	if len(parts) == 3 {
		h, m, sec := parts[0], parts[1], parts[2]
		if len(h) == 1 {
			h = "0" + h
		}
		if len(m) == 1 {
			m = "0" + m
		}
		if len(sec) == 1 {
			sec = "0" + sec
		}
		s = h + ":" + m + ":" + sec
	}
	if _, err := time.ParseInLocation("15:04:05", s, time.Local); err == nil {
		return s
	}
	return ""
}

// refreshDateFilterInputs 重建顶部日期筛选输入框（文本框，可读写；清除=重建置空）
func refreshDateFilterInputs() {
	panel := app.gw.GetElementById("date-panel")
	if panel == nil {
		return
	}
	panel.SetHtml(
		`<div class="dp-row"><div class="dp-label">从</div>` +
			`<input id="date-from" type="text" class="dlg-input" style="width:1*;" value="` + app.filter.DateFrom + `"></input></div>` +
			`<div class="dp-row"><div class="dp-label">到</div>` +
			`<input id="date-to" type="text" class="dlg-input" style="width:1*;" value="` + app.filter.DateTo + `"></input></div>` +
			`<div class="dp-row"><div style="width:1*;" class="dp-tip">按 2026-10-25 格式填，留空为不限</div>` +
			`<div class="btn-sm" data-act="date-clear" style="margin-left:0;">清除</div></div>`)
}

// ---------- 顶部置顶按钮 ----------

func refreshTopmostBtn() {
	el := app.gw.GetElementById("btn-topmost")
	if el == nil {
		return
	}
	if app.data.Topmost {
		el.AddClass("on")
		el.SetText("已置顶")
	} else {
		el.RemoveClass("on")
		el.SetText("置顶")
	}
}

// ---------- 自绘下拉面板 ----------

// renderFilterPanel 渲染顶部筛选面板：搜索框（常驻）下方的项目列表，
// 支持按项目名搜索过滤；分类/「全部」「未指定」始终可选。
func renderFilterPanel() {
	el := app.gw.GetElementById("filter-list")
	if el == nil {
		return
	}
	kw := strings.TrimSpace(app.filterProjKW)
	var sb strings.Builder
	allCls := ""
	if app.data.FilterProjectID == FilterAll {
		allCls = " on"
	}
	sb.WriteString(`<div class="fp-item` + allCls + `" data-act="filter-pick" data-id="all"><span class="sub">全部项目</span></div>`)
	noneCls := ""
	if app.data.FilterProjectID == "" {
		noneCls = " on"
	}
	sb.WriteString(`<div class="fp-item` + noneCls + `" data-act="filter-pick" data-id=""><span class="sub">未指定</span></div>`)
	cats := append([]Category{}, app.data.Categories...)
	sort.SliceStable(cats, func(i, j int) bool { return naturalLess(cats[i].Name, cats[j].Name) })
	hits := 0
	for _, c := range cats {
		ps := append([]Project{}, c.Projects...)
		sort.SliceStable(ps, func(i, j int) bool { return naturalLess(ps[i].Name, ps[j].Name) })
		if kw != "" {
			kept := ps[:0]
			for _, p := range ps {
				if app.data.projectMatches(p.ID, p.Name, kw) {
					kept = append(kept, p)
				}
			}
			ps = kept
			if len(ps) == 0 && !containsFold(c.Name, kw) {
				continue
			}
		}
		if len(ps) == 0 {
			continue
		}
		catCls := ""
		if cid, ok := parseCatFilter(app.data.FilterProjectID); ok && cid == c.ID {
			catCls = " on"
		}
		sb.WriteString(`<div class="fp-cat` + catCls + `" data-act="filter-pick" data-id="` + html.EscapeString(catFilterValue(c.ID)) +
			`"><span class="sub">` + html.EscapeString(c.Name) + `（全部）</span></div>`)
		for _, p := range ps {
			hits++
			cls := ""
			if p.ID == app.data.FilterProjectID {
				cls = " on"
			}
			sb.WriteString(`<div class="fp-item` + cls + `" data-act="filter-pick" data-id="` + html.EscapeString(p.ID) +
				`"><span class="sub">` + html.EscapeString(p.Name) + `</span></div>`)
		}
	}
	if kw != "" && hits == 0 {
		sb.WriteString(`<div class="fp-empty">无匹配项目</div>`)
	}
	el.SetHtml(sb.String())
	updateFilterLabel()
}

// clearFilterProjSearch 清空项目栏搜索词并刷新
func clearFilterProjSearch() {
	app.filterProjKW = ""
	setProgValue("filter-search", "")
	renderFilterPanel()
}

func updateFilterLabel() {
	el := app.gw.GetElementById("filter-label")
	if el == nil {
		return
	}
	switch {
	case app.data.FilterProjectID == FilterAll:
		el.SetText("全部项目")
	default:
		if cid, ok := parseCatFilter(app.data.FilterProjectID); ok {
			el.SetText("[分类] " + app.data.categoryName(cid))
		} else {
			el.SetText(app.data.projectName(app.data.FilterProjectID))
		}
	}
}

// ---------- 列表渲染 ----------

func renderList() {
	// 列表重建后 DOM 元素全部换新，武装态必须重置（否则 armedEl 成为野指针）
	app.armedID = ""
	app.armedEl = nil
	if app.armedTmr != 0 {
		app.gw.KillTimer(app.armedTmr)
		app.armedTmr = 0
	}
	listEl := app.gw.GetElementById("list")
	if listEl == nil {
		return
	}
	f := app.filter
	f.RecentDays = app.recentDays
	rows := app.data.visibleRows(app.allItems(), app.probs, f)

	// 分区：置顶记事 | 待办区（每行两个）| 试机记录区（按天分组）
	var pinnedRows, todoRows, feedRows []ListRow
	for _, r := range rows {
		switch {
		case isPinnedNoteRow(r):
			pinnedRows = append(pinnedRows, r)
		case isPendingTodoRow(r):
			todoRows = append(todoRows, r)
		default:
			feedRows = append(feedRows, r)
		}
	}

	var sb strings.Builder
	for _, r := range pinnedRows {
		sb.WriteString(renderCard(*r.Item))
	}

	// 待办区：非紧急默认收纳，其余每行两个网格
	if len(todoRows) > 0 {
		if len(pinnedRows) > 0 || len(feedRows) > 0 {
			sb.WriteString(`<div class="zone-head">待办</div>`)
		}
		var head, low []ListRow
		for _, r := range todoRows {
			if isLowPendingRow(r) {
				low = append(low, r)
			} else {
				head = append(head, r)
			}
		}
		if len(head) > 0 {
			sb.WriteString(renderTodoGrid(head))
		}
		if len(low) > 0 {
			sb.WriteString(renderLowBar(len(low)))
			if app.lowOpen {
				sb.WriteString(renderTodoGrid(low))
			}
		}
	}

	// 试机记录区：按天分组，天与天之间分割线 + 提示文案
	if len(feedRows) > 0 {
		if len(pinnedRows) > 0 || len(todoRows) > 0 {
			sb.WriteString(`<div class="zone-head">试机记录</div>`)
		}
		lastDay := ""
		for _, r := range feedRows {
			t := rowTime(r)
			dk := dayKey(t)
			if dk != lastDay {
				sb.WriteString(renderDaySep(t, lastDay == ""))
				lastDay = dk
			}
			if r.Prob != nil {
				sb.WriteString(renderProbCard(*r.Prob))
			} else {
				sb.WriteString(renderCard(*r.Item))
			}
		}
	}

	// 更早的记录点「加载更早」逐段展开（每次多显示 5 天）
	hiddenFeed := countHiddenFeed(f, len(feedRows))
	if hiddenFeed > 0 {
		sb.WriteString(`<div class="load-more" data-act="load-more">加载更早记录（还有 ` +
			fmt.Sprint(hiddenFeed) + ` 条）</div>`)
	}
	listEl.SetHtml(sb.String())

	// 统计按当前窗口内全部命中行计算（含被收纳的非紧急待办）
	allTotal := len(rows)
	pendingCount, probCount := len(todoRows), 0
	for _, r := range rows {
		if r.Prob != nil && !r.Prob.Resolved {
			probCount++
		}
	}

	// 空状态：仅当确实没有任何内容时才提示
	tip := app.gw.GetElementById("empty-tip")
	if tip != nil {
		if allTotal == 0 {
			switch {
			case app.filter.Active():
				tip.SetText("没有符合条件的记录")
			case hiddenFeed > 0:
				tip.SetText("最近 " + fmt.Sprint(app.recentDays) + " 天没有记录，点下方按钮加载更早")
			default:
				tip.SetHtml("暂无记录<br/>点击下方按钮开始记录吧")
			}
			tip.Show()
		} else {
			tip.Hide()
		}
	}

	// 日期按钮高亮：日期筛选生效或面板打开时常亮
	if btn := app.gw.GetElementById("btn-date"); btn != nil {
		dateActive := app.filter.DateFrom != "" || app.filter.DateTo != ""
		panelOpen := false
		if el := app.gw.GetElementById("date-panel"); el != nil && panelVisible(el) {
			panelOpen = true
		}
		if dateActive || panelOpen {
			btn.AddClass("on")
		} else {
			btn.RemoveClass("on")
		}
	}

	// 计数
	count := app.gw.GetElementById("count-tip")
	if count != nil {
		if app.filter.Active() {
			count.SetText(fmt.Sprintf("搜索到 %d 条", allTotal))
		} else {
			count.SetText(fmt.Sprintf("待办%d·问题%d·共%d条", pendingCount, probCount, allTotal))
		}
	}
}

// renderTodoGrid 待办区网格：每行两个卡片，奇数补空位保持对齐
func renderTodoGrid(rows []ListRow) string {
	var sb strings.Builder
	for i := 0; i < len(rows); i += 2 {
		sb.WriteString(`<div class="todo-row">`)
		sb.WriteString(`<div class="todo-cell">` + renderCard(*rows[i].Item) + `</div>`)
		if i+1 < len(rows) {
			sb.WriteString(`<div class="todo-cell">` + renderCard(*rows[i+1].Item) + `</div>`)
		} else {
			sb.WriteString(`<div class="todo-cell"></div>`)
		}
		sb.WriteString(`</div>`)
	}
	return sb.String()
}

// renderDaySep 天与天之间的分割线 + 提示文案：
// 首天标「今天/昨天/日期 的记录」，其余标注「下方是另一天的内容（日期）」
func renderDaySep(t time.Time, first bool) string {
	txt := "↓ 下方是另一天的内容（" + dayLabel(t) + "）"
	if first {
		txt = "▼ " + dayLabel(t) + " 的记录"
	}
	return `<div class="day-sep"><div class="day-sep-line"></div>` +
		`<div class="day-sep-txt">` + html.EscapeString(txt) + `</div>` +
		`<div class="day-sep-line"></div></div>`
}

// countHiddenFeed 被时间窗口挡在更早日期的记录条数（「加载更早」按钮用）
func countHiddenFeed(f FilterState, shownFeed int) int {
	fAll := f
	fAll.RecentDays = -1
	n := 0
	for _, r := range app.data.visibleRows(app.allItems(), app.probs, fAll) {
		if isFeedRow(r) {
			n++
		}
	}
	if n > shownFeed {
		return n - shownFeed
	}
	return 0
}

func renderCard(it Item) string {
	// 多项目标记：每个项目一个标签
	projTags := ""
	for _, pid := range itemProjects(it) {
		projTags += `<span class="tag">` + html.EscapeString(app.data.projectName(pid)) + `</span>`
	}
	cls := "card"
	chk := ""
	extraTags := ""

	if it.Type == TypeTodo {
		if it.Done {
			cls += " todo-done"
			extraTags += `<span class="tag done-tag">已完成</span>`
			// 完成时间参与排序，也在这里显示出来
			if !it.DoneTime.IsZero() {
				extraTags += `<span class="tag done-tag">完成 ` + fmtTime(it.DoneTime) + `</span>`
			}
		} else {
			// 紧急浅红 / 普通浅黄 / 非紧急浅灰
			cls += " todo-pending"
			if it.Urgent {
				cls += " urgent"
				extraTags += `<span class="tag urgent-tag">紧急</span>`
			} else if it.Low {
				cls += " low"
				extraTags += `<span class="tag low-tag">非紧急</span>`
			}
			if it.DueDate != "" {
				if dd, err := time.ParseInLocation("2006-01-02", it.DueDate, time.Local); err == nil {
					extraTags += `<span class="tag due-tag">截止 ` + html.EscapeString(it.DueDate)
					if it.DueTime != "" {
						extraTags += ` ` + html.EscapeString(it.DueTime)
					}
					extraTags += ` ` + weekName(dd) + `</span>`
				} else {
					extraTags += `<span class="tag due-tag">截止 ` + html.EscapeString(it.DueDate) + `</span>`
				}
			}
		}
		checked := ""
		if it.Done {
			checked = " on"
		}
		chk = `<div class="chk` + checked + `" data-act="todo-toggle" data-id="` + it.ID + `">√</div>`
	} else if it.Pinned || it.ProjPinned {
		// 项目置顶只在当前视图生效时才给置顶底色；标签始终显示，主界面也能看出状态
		if app.data.pinEffective(it) {
			cls += " note-pinned"
		}
		if it.Pinned {
			extraTags += `<span class="tag pin-tag">置顶</span>`
		} else {
			extraTags += `<span class="tag proj-pin-tag">项目置顶</span>`
		}
	}

	textCls := "card-text"
	if it.Type == TypeTodo && it.Done {
		textCls += " done-text"
	}

	linksHTML := ""
	if len(it.Links) > 0 {
		linksHTML = `<div class="card-links">`
		for _, l := range it.Links {
			linksHTML += `<div class="link-row"><div class="link-item" data-act="link-open" data-path="` +
				html.EscapeString(l.Path) + `">` +
				html.EscapeString(l.Name) + `</div><span class="link-arrow">↗ 文件夹</span></div>`
		}
		linksHTML += `</div>`
	}

	// 子待办清单
	subHTML := ""
	if len(it.SubTodos) > 0 {
		subHTML = `<div class="sub-list">`
		for _, st := range it.SubTodos {
			subCls := "sub-chk"
			subTxt := "sub-text"
			if st.Done {
				subCls += " on"
				subTxt += " done"
			}
			subHTML += `<div class="sub-row">` +
				`<div class="` + subCls + `" data-act="sub-toggle" data-id="` + it.ID + `" data-sub="` + st.ID + `">√</div>` +
				`<div class="` + subTxt + `">` + html.EscapeString(st.Text) + `</div>` +
				`<div class="sub-del" data-act="sub-del" data-id="` + it.ID + `" data-sub="` + st.ID + `">×</div></div>`
		}
		subHTML += `</div>`
	}

	// 置顶按钮（记事）：绿=全局置顶，蓝=仅项目内置顶（点一下升为全局置顶）
	pinHTML := ""
	if it.Type == TypeNote {
		pinCls := "btn-pin"
		pinTitle := "置顶"
		if it.Pinned {
			pinCls += " on"
			pinTitle = "取消置顶"
		} else if it.ProjPinned {
			pinCls += " proj"
			pinTitle = "仅项目内置顶（点击改为全局置顶）"
		}
		pinHTML = `<div class="` + pinCls + `" data-act="note-pin" data-id="` + it.ID + `" title="` + pinTitle + `">钉</div>`
	}

	// 卡片分三层：勾选框 | 可点击编辑区（文本+元信息+子待办） | 链接区 | 置顶
	// 删除改右键菜单（见 onMouseDown），卡片上不再放删除按钮
	return `<div class="` + cls + `" data-id="` + it.ID + `">` + chk +
		`<div class="card-mid">` +
		`<div class="card-click" data-act="card-edit" data-id="` + it.ID + `">` +
		`<div class="` + textCls + `">` + renderText(it.Text) + `</div>` +
		`<div class="card-meta">` +
		projTags +
		extraTags +
		`<span class="meta-time">` + fmtTime(it.Time) + `</span>` +
		`</div></div>` +
		subHTML +
		linksHTML +
		`</div>` +
		pinHTML +
		`</div>`
}

// renderText 输出正文：先转义 HTML，再把 **文字** 或 ==文字== 渲染成高亮，
// 最后把换行转成 <br/>。
// HTMLayout 不渲染文本节点里的换行符（CSS white-space:pre-wrap 对它无效），
// 记事里写的分段在卡片上会挤成一大坨，必须显式输出 <br/> 才会分段。
func renderText(s string) string {
	return strings.ReplaceAll(renderTextInline(s), "\n", "<br/>")
}

// renderTextInline 处理转义与高亮标记，换行保留为 \n 交给 renderText 统一转换。
func renderTextInline(s string) string {
	// 统一 Windows/老式换行，避免 \r\n 生成两个 <br/>
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	esc := html.EscapeString(s)
	var b strings.Builder
	for {
		// 先找 ** 或 == 中更靠前的标记
		iStar := strings.Index(esc, "**")
		iEq := strings.Index(esc, "==")
		i, mark := -1, ""
		switch {
		case iStar >= 0 && (iEq < 0 || iStar <= iEq):
			i, mark = iStar, "**"
		case iEq >= 0:
			i, mark = iEq, "=="
		}
		if i < 0 {
			b.WriteString(esc)
			return b.String()
		}
		b.WriteString(esc[:i])
		rest := esc[i+len(mark):]
		j := strings.Index(rest, mark)
		if j < 0 { // 没有配对的结束标记，原样输出
			b.WriteString(esc[i:])
			return b.String()
		}
		inner := rest[:j]
		if strings.TrimSpace(inner) == "" { // 空标记不吞，原样输出继续找
			b.WriteString(mark)
			esc = rest
			continue
		}
		b.WriteString(`<span class="hl">` + inner + `</span>`)
		esc = rest[j+len(mark):]
	}
}

// renderLowBar 非紧急待办的收纳条（默认收纳，点击展开全部）
func renderLowBar(count int) string {
	if app.lowOpen {
		return `<div class="low-bar" data-act="low-toggle">非紧急待办 ` + fmt.Sprint(count) +
			` 条 ▼ 点击收起</div>`
	}
	return `<div class="low-bar" data-act="low-toggle">非紧急待办 ` + fmt.Sprint(count) +
		` 条 ▶ 点击展开</div>`
}

// renderProbCard 问题排查卡片：默认折叠，点击头部展开/收起
func renderProbCard(p Problem) string {
	cls := "card prob-card"
	expanded := app.probExpanded[p.ID]
	if p.Resolved {
		cls += " prob-resolved"
	}
	if expanded {
		cls += " prob-open"
	}

	chkCls := "chk prob-chk"
	if p.Resolved {
		chkCls += " on"
	}
	chk := `<div class="` + chkCls + `" data-act="prob-resolve" data-id="` + p.ID + `">√</div>`

	tags := `<span class="tag prob-tag">问题排查</span>`
	for _, pid := range probProjects(p) {
		tags += `<span class="tag">` + html.EscapeString(app.data.projectName(pid)) + `</span>`
	}
	if p.Resolved {
		tags += `<span class="tag done-tag">已解决</span>`
	} else {
		tags += `<span class="tag urgent-tag">未解决</span>`
	}

	arrow := "▶ 展开"
	if expanded {
		arrow = "▼ 收起"
	}

	head := `<div class="card-click" data-act="prob-expand" data-id="` + p.ID + `">` +
		`<div class="card-text">` + renderText(p.Name) + `</div>` +
		`<div class="card-meta">` + tags +
		`<span class="meta-time">` + fmtTime(p.Time) + `</span>` +
		`<span class="expand-arrow">` + arrow + `</span>` +
		`</div></div>`

	body := ""
	if expanded {
		var sb strings.Builder
		// 档案
		sb.WriteString(`<div class="prob-sec"><div class="prob-sec-title">档案</div>`)
		if p.ProfileText != "" {
			sb.WriteString(`<div class="prob-text">` + renderText(p.ProfileText) + `</div>`)
		}
		for _, l := range p.ProfileLinks {
			sb.WriteString(`<div class="link-row"><div class="link-item" data-act="link-open" data-path="` +
				html.EscapeString(l.Path) + `">` +
				html.EscapeString(l.Name) + `</div><span class="link-arrow">↗ 文件夹</span></div>`)
		}
		if p.ProfileText == "" && len(p.ProfileLinks) == 0 {
			sb.WriteString(`<div class="prob-empty">暂无档案，点「编辑」添加</div>`)
		}
		sb.WriteString(`</div>`)
		// 纪实
		sb.WriteString(`<div class="prob-sec"><div class="prob-sec-title">纪实` +
			`<div class="btn-sm" data-act="log-add" data-id="` + p.ID + `" style="height:24px;padding:0 10px;margin-left:10px;">+ 添加</div></div>`)
		if len(p.Log) == 0 {
			sb.WriteString(`<div class="prob-empty">暂无纪实</div>`)
		}
		for _, e := range p.Log {
			sb.WriteString(`<div class="prob-log-row">` +
				`<div class="prob-log-head"><span class="prob-log-time">` + fmtTime(e.Time) + `</span>` +
				`<div class="prob-log-acts">` +
				`<div class="btn-sm" data-act="log-edit" data-id="` + p.ID + `" data-entry="` + e.ID + `" style="height:22px;padding:0 8px;font-size:9pt;">编辑</div>` +
				`<div class="btn-sm danger" data-act="log-del" data-id="` + p.ID + `" data-entry="` + e.ID + `" style="height:22px;padding:0 8px;font-size:9pt;margin-left:6px;">删除</div>` +
				`</div></div>` +
				`<div class="prob-text">` + renderText(e.Text) + `</div>`)
			for _, l := range e.Links {
				sb.WriteString(`<div class="link-row"><div class="link-item" data-act="link-open" data-path="` +
					html.EscapeString(l.Path) + `">` +
					html.EscapeString(l.Name) + `</div><span class="link-arrow">↗ 文件夹</span></div>`)
			}
			sb.WriteString(`</div>`)
		}
		sb.WriteString(`</div>`)
		// 操作行
		sb.WriteString(`<div class="prob-acts">` +
			`<div class="btn-sm primary" data-act="prob-edit" data-id="` + p.ID + `" style="height:26px;">编辑档案</div>` +
			`</div>`)
		body = `<div class="prob-body">` + sb.String() + `</div>`
	}

	return `<div class="` + cls + `" data-id="` + p.ID + `">` + chk +
		`<div class="card-mid">` + head + body + `</div>` +
		`</div>`
}

// ---------- 事件分发 ----------

func attrOrParent(elem *gohl.Element, key string) (string, bool) {
	if v, ok := elem.Attr(key); ok {
		return v, true
	}
	if p := elem.SelectParent("[" + key + "]"); p != nil {
		if v, ok := p.Attr(key); ok {
			return v, true
		}
	}
	return "", false
}

func hideAllPanels() {
	hideDialog("filter-panel")
	hideDialog("date-panel")
	if btn := app.gw.GetElementById("btn-date"); btn != nil {
		btn.RemoveClass("on")
	}
	hideDialog("note-cat-panel")
	hideDialog("note-proj-panel")
	hideDialog("todo-cat-panel")
	hideDialog("todo-proj-panel")
	hideDialog("prob-cat-panel")
	hideDialog("prob-proj-panel")
}

func onClick(elem *gohl.Element) {
	if elem == nil {
		return
	}
	act, ok := attrOrParent(elem, "data-act")
	if !ok {
		return
	}
	// 点击其他操作时解除删除武装态（点同一个删除按钮除外，交由 handleDelete 处理）
	if act != "del" && app.armedID != "" {
		disarmDelete()
	}
	switch act {
	case "link-open":
		// 打开链接所在的文件夹（不是打开文件本身）。用显式按钮处理，
		// 不走 <a href> 超链接默认行为，避免被 HTMLayout 直接用关联程序打开文件
		// 及其中文路径乱码。
		if p, ok := attrOrParent(elem, "data-path"); ok {
			openPath(uintptr(app.gw.GetHwnd()), p)
		}

	case "win-min":
		// 最小化到右下角托盘（无边框窗口本就不显示在任务栏）
		hideToTray()

	case "win-max":
		// 最大化 / 还原；最大化时窗口区域改直角，圆角会切掉四角
		// （随后的 WM_SIZE 会再 syncWindowShape + 全量重排一次）
		hwnd := uintptr(app.gw.GetHwnd())
		if isZoomed(hwnd) {
			app.gw.Restore()
			applyRoundedRegion(hwnd, cornerRadius)
		} else {
			app.gw.Maximize()
			clearWindowRegion(hwnd)
		}

	case "win-close":
		exitApp()

	case "toggle-topmost":
		app.data.Topmost = !app.data.Topmost
		setTopmost(uintptr(app.gw.GetHwnd()), app.data.Topmost)
		refreshTopmostBtn()
		save()

	case "add-note":
		hideAllPanels()
		openNoteDialog("")

	case "add-todo":
		hideAllPanels()
		openTodoDialog("")

	case "open-ai":
		openAIDialog()

	case "ai-close":
		// 关闭对话框时中断在途请求，避免后台一直占着连接
		stopAISend()
		hideDialog("dlg-ai-mask")

	case "ai-tab":
		if app.aiBusy {
			showToast("正在处理，可点「停止」中断后再切换")
			return
		}
		if mode, ok := attrOrParent(elem, "data-mode"); ok {
			app.aiMode = mode
			app.aiNotice = ""
			renderAIDialog()
		}

	case "ai-send":
		startAISend()

	case "ai-summary":
		if period, ok := attrOrParent(elem, "data-period"); ok {
			startAISummary(period)
		}

	case "ai-summary-note":
		editAISummaryAsNote()

	case "ai-stop":
		stopAISend()

	case "ai-settings-save":
		saveAISettings()

	case "ai-settings-test":
		startAITest()

	case "ai-clear-key":
		clearAIAPIKey()

	case "ai-save-item":
		if raw, ok := attrOrParent(elem, "data-index"); ok {
			if index, err := strconv.Atoi(raw); err == nil {
				saveAIItem(index)
			}
		}

	case "ai-save-all":
		saveAllAIItems()

	case "ai-edit-item":
		if raw, ok := attrOrParent(elem, "data-index"); ok {
			if index, err := strconv.Atoi(raw); err == nil {
				editAIItem(index)
			}
		}

	case "ai-open-record":
		if id, ok := attrOrParent(elem, "data-id"); ok {
			openAISearchRecord(id)
		}

	case "card-edit":
		// 点击卡片进入编辑（记事/待办均可改内容、时间、项目）
		if id, ok := attrOrParent(elem, "data-id"); ok {
			if it := app.findItem(id); it != nil {
				hideAllPanels()
				if it.Type == TypeTodo {
					openTodoDialog(id)
				} else {
					openNoteDialog(id)
				}
			}
		}

	case "todo-toggle":
		if id, ok := attrOrParent(elem, "data-id"); ok {
			toggleTodo(id)
		}

	case "note-pin":
		if id, ok := attrOrParent(elem, "data-id"); ok {
			togglePin(id)
		}

	case "sub-toggle":
		if id, ok := attrOrParent(elem, "data-id"); ok {
			subID, _ := attrOrParent(elem, "data-sub")
			toggleSubTodo(id, subID)
		}

	case "sub-del":
		if id, ok := attrOrParent(elem, "data-id"); ok {
			subID, _ := attrOrParent(elem, "data-sub")
			handleSubDel(id, subID, elem)
		}

	case "sub-add":
		addDraftSub()

	case "sub-del-draft":
		if subID, ok := attrOrParent(elem, "data-sub"); ok {
			subs := app.draftSubs[:0]
			for _, st := range app.draftSubs {
				if st.ID != subID {
					subs = append(subs, st)
				}
			}
			app.draftSubs = subs
			renderDraftSubs()
		}

	case "add-prob":
		hideAllPanels()
		openProbDialog("")

	case "prob-resolve":
		if id, ok := attrOrParent(elem, "data-id"); ok {
			toggleProbResolved(id)
		}

	case "prob-expand":
		if id, ok := attrOrParent(elem, "data-id"); ok {
			app.probExpanded[id] = !app.probExpanded[id]
			renderList()
		}

	case "prob-edit":
		if id, ok := attrOrParent(elem, "data-id"); ok {
			hideAllPanels()
			openProbDialog(id)
		}

	case "prob-del":
		if id, ok := attrOrParent(elem, "data-id"); ok {
			handleProbDelete(id, elem)
		}

	case "prob-save":
		saveProbDialog()

	case "prob-cancel", "log-cancel":
		hideAllPanels()
		hideDialog("dlg-prob-mask")
		hideDialog("dlg-log-mask")

	case "log-add":
		if id, ok := attrOrParent(elem, "data-id"); ok {
			openLogDialog(id, "")
		}

	case "log-edit":
		if id, ok := attrOrParent(elem, "data-id"); ok {
			entryID, _ := attrOrParent(elem, "data-entry")
			openLogDialog(id, entryID)
		}

	case "log-del":
		if id, ok := attrOrParent(elem, "data-id"); ok {
			entryID, _ := attrOrParent(elem, "data-entry")
			handleLogDelete(id, entryID, elem)
		}

	case "log-save":
		saveLogDialog()

	case "load-more":
		app.recentDays += loadMoreStepDays
		renderList()

	case "note-cancel", "todo-cancel", "proj-close":
		hideAllPanels()
		hideDialog("dlg-note-mask")
		hideDialog("dlg-todo-mask")
		hideDialog("dlg-proj-mask")

	case "note-save":
		saveNoteDialog()

	case "todo-save":
		saveTodoDialog()

	case "pick-file":
		p := pickFile(uintptr(app.gw.GetHwnd()))
		if p != "" {
			addDraftLinkTo(currentLinkTarget(), p)
		}

	case "pick-folder":
		p := pickFolder(uintptr(app.gw.GetHwnd()))
		if p != "" {
			addDraftLinkTo(currentLinkTarget(), p)
		}

	case "link-del":
		removeDraftLinkFrom(currentLinkTarget(), elem)

	case "prob-link-del":
		removeDraftLinkFrom("prob", elem)

	case "log-link-del":
		removeDraftLinkFrom("log", elem)

	case "todo-urgent":
		setTodoPriority("urgent")

	case "todo-normal":
		setTodoPriority("normal")

	case "todo-low":
		setTodoPriority("low")

	case "low-toggle":
		// 非紧急待办：默认收纳，点击展开全部 / 再点收起
		app.lowOpen = !app.lowOpen
		renderList()

	case "note-pin-on":
		app.gw.GetElementById("note-pin-on").AddClass("on")
		app.gw.GetElementById("note-pin-off").RemoveClass("on")
		app.gw.GetElementById("note-pin-proj").RemoveClass("on")

	case "note-pin-off":
		app.gw.GetElementById("note-pin-off").AddClass("on")
		app.gw.GetElementById("note-pin-on").RemoveClass("on")
		app.gw.GetElementById("note-pin-proj").RemoveClass("on")

	case "note-pin-proj":
		app.gw.GetElementById("note-pin-proj").AddClass("on")
		app.gw.GetElementById("note-pin-on").RemoveClass("on")
		app.gw.GetElementById("note-pin-off").RemoveClass("on")

	case "manage-proj":
		hideAllPanels()
		openProjDialog()

	case "proj-add-new":
		createProjectFile(
			strings.TrimSpace(app.gw.GetElementValue("proj-new-cat")),
			strings.TrimSpace(app.gw.GetElementValue("proj-new-proj")),
		)

	case "proj-add-item":
		// 分类名在 data-cat 上，行内输入框 ID 在 data-input 上
		catName, ok1 := attrOrParent(elem, "data-cat")
		inputID, ok2 := attrOrParent(elem, "data-input")
		if ok1 && ok2 {
			createProjectFile(catName, strings.TrimSpace(app.gw.GetElementValue(inputID)))
		}

	case "proj-alias-edit":
		// 打开该项目的别名编辑行（再点一次收起）
		if id, ok := attrOrParent(elem, "data-id"); ok {
			if app.editingAliasPID == id {
				app.editingAliasPID = ""
			} else {
				app.editingAliasPID = id
			}
			renderProjDialog()
		}

	case "proj-alias-save":
		if id, ok := attrOrParent(elem, "data-id"); ok {
			raw := app.gw.GetElementValue("proj-alias-input")
			app.data.setProjectAliases(id, parseAliasList(raw))
			app.editingAliasPID = ""
			save()
			renderProjDialog()
			renderFilterPanel() // 别名参与项目栏搜索
		}

	case "proj-alias-cancel":
		app.editingAliasPID = ""
		renderProjDialog()

	case "del":
		if id, ok := attrOrParent(elem, "data-id"); ok {
			handleDelete(id, elem)
		}

	case "search-clear":
		app.filter.Keyword = ""
		setProgValue("search-input", "")
		app.recentDays = defaultRecentDays
		renderList()

	case "date-clear":
		app.filter.DateFrom = ""
		app.filter.DateTo = ""
		refreshDateFilterInputs() // date 行为不支持 SetValue，重建元素
		app.recentDays = defaultRecentDays
		renderList()

	case "filter-search-clear":
		clearFilterProjSearch()

	case "filter-toggle":
		rescanProjects() // 打开筛选面板时同步磁盘上的项目文件
		if !panelVisible(app.gw.GetElementById("filter-panel")) {
			clearFilterProjSearch() // 每次打开从完整列表开始
		}
		renderFilterPanel()
		togglePanel("filter-panel")

	case "date-toggle":
		togglePanel("date-panel")
		renderList() // 同步日期按钮高亮

	case "filter-pick":
		if id, ok := attrOrParent(elem, "data-id"); ok {
			app.data.FilterProjectID = id
			if id == FilterAll {
				app.filter = FilterState{}
				setProgValue("search-input", "")
				refreshDateFilterInputs()
			}
			app.recentDays = defaultRecentDays
			save()
			renderFilterPanel()
			hideDialog("filter-panel")
			renderList()
		}

	case "note-cat-toggle":
		app.gw.GetElementById("note-cat-panel").SetHtml(buildCatPanelHTML(app.noteCatID))
		togglePanel("note-cat-panel")

	case "todo-cat-toggle":
		app.gw.GetElementById("todo-cat-panel").SetHtml(buildCatPanelHTML(app.todoCatID))
		togglePanel("todo-cat-panel")

	case "prob-cat-toggle":
		app.gw.GetElementById("prob-cat-panel").SetHtml(buildCatPanelHTML(app.probCatID))
		togglePanel("prob-cat-panel")

	case "note-proj-open":
		toggleProjPanel("note")

	case "todo-proj-open":
		toggleProjPanel("todo")

	case "prob-proj-open":
		toggleProjPanel("prob")

	case "cat-pick":
		if id, ok := attrOrParent(elem, "data-id"); ok {
			notePanel := app.gw.GetElementById("note-cat-panel")
			if notePanel != nil && panelVisible(notePanel) {
				app.noteCatID = id
				app.gw.GetElementById("note-cat-label").SetText(catDisplayName(id))
				hideDialog("note-cat-panel")
			}
			todoPanel := app.gw.GetElementById("todo-cat-panel")
			if todoPanel != nil && panelVisible(todoPanel) {
				app.todoCatID = id
				app.gw.GetElementById("todo-cat-label").SetText(catDisplayName(id))
				hideDialog("todo-cat-panel")
			}
			probPanel := app.gw.GetElementById("prob-cat-panel")
			if probPanel != nil && panelVisible(probPanel) {
				app.probCatID = id
				app.gw.GetElementById("prob-cat-label").SetText(catDisplayName(id))
				hideDialog("prob-cat-panel")
			}
		}

	case "proj-pick":
		if id, ok := attrOrParent(elem, "data-id"); ok {
			kind := visibleProjKind()
			if kind == "" {
				return
			}
			// 点选即确认：加入/移出选择后面板立即收起，无需再点「完成」；
			// 需要多选时再按 ▼（或继续输入）展开继续点
			if id == "" {
				setProjIDs(kind, nil) // 选「未指定」等于清空
			} else {
				toggleProjID(kind, id)
			}
			setProgValue(kind+"-proj-input", "")
			hideDialog(kind + "-proj-panel")
			renderProjSelection(kind)
		}

	case "proj-unpick":
		if id, ok := attrOrParent(elem, "data-id"); ok {
			kind := visibleProjKind()
			if kind == "" {
				return
			}
			toggleProjID(kind, id)
			renderProjSelection(kind)
			el := app.gw.GetElementById(kind + "-proj-panel")
			if el != nil && panelVisible(el) {
				el.SetHtml(buildProjOptionsHTML(catIDOf(kind), "", projIDsOf(kind)))
			}
		}
	}
}

// visibleProjKind 判断当前哪个对话框的项目面板在显示
func visibleProjKind() string {
	for _, kind := range []string{"note", "todo", "prob"} {
		if el := app.gw.GetElementById(kind + "-proj-sel"); el != nil {
			if p := app.gw.GetElementById(kind + "-proj-panel"); p != nil && panelVisible(p) {
				return kind
			}
		}
	}
	// 面板已关闭时，按哪个对话框打开着来判断
	for _, kind := range []string{"note", "todo", "prob"} {
		if el := app.gw.GetElementById("dlg-" + kind + "-mask"); el != nil && panelVisible(el) {
			return kind
		}
	}
	return ""
}

func catIDOf(kind string) string {
	switch kind {
	case "todo":
		return app.todoCatID
	case "prob":
		return app.probCatID
	default:
		return app.noteCatID
	}
}

func catDisplayName(cid string) string {
	if cid == "" {
		return "全部分类"
	}
	return app.data.categoryName(cid)
}

// panelVisible 判断面板是否处于显示状态（class 含 show）
func panelVisible(el *gohl.Element) bool {
	if el == nil {
		return false
	}
	if cls, ok := el.Attr("class"); ok {
		for _, c := range strings.Fields(cls) {
			if c == "show" {
				return true
			}
		}
	}
	return false
}

func togglePanel(id string) {
	el := app.gw.GetElementById(id)
	if el == nil {
		return
	}
	if panelVisible(el) {
		el.Hide()
	} else {
		el.Show()
		positionPanel(id)
	}
}

// panelAnchors 顶部弹出面板 → 锚点按钮（面板贴在按钮正下方，窗口缩放后也跟随）
var panelAnchors = map[string]string{
	"filter-panel": "filter-btn",
	"date-panel":   "btn-date",
}

// positionPanel 把面板定位到锚点按钮左下角，并保证不超出窗口右边界
func positionPanel(id string) {
	anchorID, ok := panelAnchors[id]
	if !ok {
		return
	}
	anchor := app.gw.GetElementById(anchorID)
	el := app.gw.GetElementById(id)
	if anchor == nil || el == nil {
		return
	}
	al, _, ar, ab := anchor.ContentViewBox()
	if ar <= al {
		return
	}
	pw, ph := el.ContentBoxSize()
	if pw <= 0 {
		return
	}
	cw, ch := getClientSize(uintptr(app.gw.GetHwnd()))
	left := al
	// 右侧溢出时往左回移
	if cw > 0 && left+pw > cw-6 {
		left = cw - 6 - pw
	}
	if left < 6 {
		left = 6
	}
	top := ab + 4
	// 下方溢出时往上翻（贴在按钮上方）
	if ch > 0 && ph > 0 && top+ph > ch-6 {
		if alt := ab - 4 - ph; alt >= 6 {
			top = alt
		} else {
			top = ch - 6 - ph
			if top < 6 {
				top = 6
			}
		}
	}
	el.SetStyle("left", fmt.Sprint(left)+"px")
	el.SetStyle("top", fmt.Sprint(top)+"px")
	el.Update(true, true, true, true, true)
}

// repositionVisiblePanels 窗口尺寸变化后重新定位仍可见的顶部面板
func repositionVisiblePanels() {
	for id := range panelAnchors {
		el := app.gw.GetElementById(id)
		if el != nil && panelVisible(el) {
			positionPanel(id)
		}
	}
}

func projectDisplayName(pid string) string {
	if pid == "" {
		return "未指定"
	}
	return app.data.projectName(pid)
}

// ---------- 对话框项目选择（分类 + 项目搜索） ----------

// buildCatPanelHTML 分类选择面板："全部分类" + 各分类（含项目数）
func buildCatPanelHTML(selected string) string {
	var sb strings.Builder
	cls := ""
	if selected == "" {
		cls = " on"
	}
	sb.WriteString(`<div class="dd-item` + cls + `" data-act="cat-pick" data-id=""><span class="sub">全部分类</span></div>`)
	cats := append([]Category{}, app.data.Categories...)
	sort.SliceStable(cats, func(i, j int) bool { return naturalLess(cats[i].Name, cats[j].Name) })
	for _, c := range cats {
		cls := ""
		if c.ID == selected {
			cls = " on"
		}
		sb.WriteString(`<div class="dd-item` + cls + `" data-act="cat-pick" data-id="` + html.EscapeString(c.ID) +
			`"><span class="sub">` + html.EscapeString(c.Name) + `（` + fmt.Sprint(len(c.Projects)) + `）</span></div>`)
	}
	return sb.String()
}

// projIDsOf / setProjIDs 取/设某类对话框当前选中的项目（可多选）
func projIDsOf(kind string) []string {
	switch kind {
	case "todo":
		return app.todoProjIDs
	case "prob":
		return app.probProjIDs
	default:
		return app.noteProjIDs
	}
}

func setProjIDs(kind string, ids []string) {
	switch kind {
	case "todo":
		app.todoProjIDs = ids
	case "prob":
		app.probProjIDs = ids
	default:
		app.noteProjIDs = ids
	}
}

// toggleProjID 切换某个项目的选中状态（多选）
func toggleProjID(kind, id string) {
	cur := projIDsOf(kind)
	out := []string{}
	has := false
	for _, p := range cur {
		if p == id {
			has = true
			continue
		}
		out = append(out, p)
	}
	if !has {
		out = append(out, id)
	}
	setProjIDs(kind, out)
}

// renderProjSelection 渲染对话框里「已选项目」的标签行（点 × 移除）
func renderProjSelection(kind string) {
	el := app.gw.GetElementById(kind + "-proj-sel")
	if el == nil {
		return
	}
	ids := projIDsOf(kind)
	if len(ids) == 0 {
		el.SetHtml(`<div class="proj-sel-empty">未指定项目（可多选）</div>`)
		return
	}
	var sb strings.Builder
	for _, id := range ids {
		sb.WriteString(`<div class="proj-chip"><span class="proj-chip-name">` +
			html.EscapeString(app.data.projectName(id)) + `</span>` +
			`<div class="proj-chip-del" data-act="proj-unpick" data-id="` + html.EscapeString(id) + `">×</div></div>`)
	}
	el.SetHtml(sb.String())
}

// buildProjOptionsHTML 项目选项列表：filter 非空时跨全部分类模糊匹配；
// 否则 catID 非空时只列该分类。已选项带 on 与 ✓ 标记（支持多选）。
func buildProjOptionsHTML(catID, filter string, selected []string) string {
	var sb strings.Builder
	sel := map[string]bool{}
	for _, id := range selected {
		sel[id] = true
	}
	// 顶部提示条：点选即确认（可多选，再按 ▾ 继续添加）
	sb.WriteString(`<div class="dd-head"><span class="dd-head-tip">已选 ` + fmt.Sprint(len(selected)) +
		` 项 · 点选即确认，可多选</span></div>`)
	noneCls := ""
	if len(selected) == 0 {
		noneCls = " on"
	}
	sb.WriteString(`<div class="dd-item` + noneCls + `" data-act="proj-pick" data-id=""><span class="sub">未指定</span></div>`)
	cats := append([]Category{}, app.data.Categories...)
	sort.SliceStable(cats, func(i, j int) bool { return naturalLess(cats[i].Name, cats[j].Name) })
	if catID != "" && filter == "" {
		cats = filterCats(cats, catID)
	}
	found := 0
	for _, c := range cats {
		ps := append([]Project{}, c.Projects...)
		sort.SliceStable(ps, func(i, j int) bool { return naturalLess(ps[i].Name, ps[j].Name) })
		if filter != "" {
			kept := ps[:0]
			for _, p := range ps {
				if app.data.projectMatches(p.ID, p.Name, filter) {
					kept = append(kept, p)
				}
			}
			ps = kept
		}
		if len(ps) == 0 {
			continue
		}
		sb.WriteString(`<div class="dd-cat">` + html.EscapeString(c.Name) + `</div>`)
		for _, p := range ps {
			found++
			cls := ""
			mark := ""
			if sel[p.ID] {
				cls = " on"
				mark = "✓"
			}
			sb.WriteString(`<div class="dd-item` + cls + `" data-act="proj-pick" data-id="` + html.EscapeString(p.ID) +
				`"><span class="dd-check">` + mark + `</span><span class="sub">` + html.EscapeString(p.Name) + `</span></div>`)
		}
	}
	if found == 0 {
		sb.WriteString(`<div class="dd-empty">无匹配项目</div>`)
	}
	return sb.String()
}

func filterCats(cats []Category, catID string) []Category {
	out := cats[:0]
	for _, c := range cats {
		if c.ID == catID {
			out = append(out, c)
		}
	}
	return out
}

// toggleProjPanel ▾ 按钮：面板已开则收起，否则展开（不经输入直接浏览全部项目）
func toggleProjPanel(kind string) {
	if el := app.gw.GetElementById(kind + "-proj-panel"); el != nil && panelVisible(el) {
		el.Hide()
		return
	}
	renderProjOptions(kind)
}

// onProjInputChanged 项目号输入框内容变化：有输入才弹候选面板，清空输入则收起。
// 默认状态下拉一律不展开；▼ 按钮用于不经输入直接浏览全部项目。
func onProjInputChanged(kind string) {
	inputID := kind + "-proj-input"
	text := strings.TrimSpace(app.gw.GetElementValue(inputID))
	if text == "" || text == "未指定" {
		hideDialog(kind + "-proj-panel")
		return
	}
	renderProjOptions(kind)
}

// renderProjOptions 依据输入框内容刷新项目面板并显示（点选即确认，可多选）
func renderProjOptions(kind string) {
	inputID, panelID := "note-proj-input", "note-proj-panel"
	catID := app.noteCatID
	if kind == "todo" {
		inputID, panelID = "todo-proj-input", "todo-proj-panel"
		catID = app.todoCatID
	}
	if kind == "prob" {
		inputID, panelID = "prob-proj-input", "prob-proj-panel"
		catID = app.probCatID
	}
	text := strings.TrimSpace(app.gw.GetElementValue(inputID))
	if text == "未指定" {
		text = ""
	}
	el := app.gw.GetElementById(panelID)
	if el == nil {
		return
	}
	el.SetHtml(buildProjOptionsHTML(catID, text, projIDsOf(kind)))
	el.Show()
	renderProjSelection(kind)
}

// resolveProjectInput 保存时确定项目列表：已点选的 + 输入框里写全的项目名（跨分类精确匹配）
func resolveProjectInput(kind string) []string {
	ids := append([]string{}, projIDsOf(kind)...)
	inputID := "note-proj-input"
	if kind == "todo" {
		inputID = "todo-proj-input"
	}
	if kind == "prob" {
		inputID = "prob-proj-input"
	}
	text := strings.TrimSpace(app.gw.GetElementValue(inputID))
	if text != "" && text != "未指定" {
		if found, ok := app.data.findProjectByName(text); ok {
			dup := false
			for _, id := range ids {
				if id == found {
					dup = true
				}
			}
			if !dup {
				ids = append(ids, found)
			}
		}
	}
	return ids
}

// ---------- 复选框（完成待办） ----------

// toggleTodo 翻转待办完成状态并落盘重绘
func toggleTodo(id string) {
	pid, i := app.findItemPos(id)
	if i < 0 {
		return
	}
	it := &app.items[pid][i]
	if it.Type != TypeTodo {
		return
	}
	it.Done = !it.Done
	if it.Done {
		it.DoneTime = time.Now()
	} else {
		it.DoneTime = time.Time{}
	}
	saveProject(pid)
	renderList() // 完成后按时间倒序混排
}

func onCheckChanged(elem *gohl.Element) {
	id, ok := attrOrParent(elem, "data-id")
	if !ok {
		return
	}
	// 原生 checkbox 的 BUTTON_STATE_CHANGED：直接翻转数据模型（事件派发时 DOM 属性可能尚未同步）
	toggleTodo(id)
}

// ---------- 记事置顶 ----------

// togglePin 翻转记事置顶状态并落盘重绘
func togglePin(id string) {
	pid, i := app.findItemPos(id)
	if i < 0 {
		return
	}
	it := &app.items[pid][i]
	if it.Type != TypeNote {
		return
	}
	it.Pinned = !it.Pinned
	if it.Pinned {
		it.ProjPinned = false // 两种置顶互斥：升为全局置顶时清掉项目置顶
	}
	saveProject(pid)
	renderList()
}

// toggleProjPin 翻转「仅项目内置顶」：与全局置顶互斥。
// 设置后只有筛选到所属项目时才显示在最上方，主界面按普通记事排序。
func toggleProjPin(id string) {
	pid, i := app.findItemPos(id)
	if i < 0 {
		return
	}
	it := &app.items[pid][i]
	if it.Type != TypeNote {
		return
	}
	it.ProjPinned = !it.ProjPinned
	if it.ProjPinned {
		it.Pinned = false
		showToast("已设为仅项目内置顶：筛到该项目时才在最上方")
	} else {
		showToast("已取消仅项目内置顶")
	}
	saveProject(pid)
	renderList()
}

// ---------- 子待办 ----------

// toggleSubTodo 翻转子待办完成状态
func toggleSubTodo(id, subID string) {
	pid, i := app.findItemPos(id)
	if i < 0 {
		return
	}
	it := &app.items[pid][i]
	for j := range it.SubTodos {
		if it.SubTodos[j].ID == subID {
			it.SubTodos[j].Done = !it.SubTodos[j].Done
			saveProject(pid)
			renderList()
			return
		}
	}
}

// handleSubDel 两步确认删除子待办
func handleSubDel(id, subID string, elem *gohl.Element) {
	key := "sub:" + id + ":" + subID
	if app.armedID == key {
		disarmDelete()
		pid, i := app.findItemPos(id)
		if i < 0 {
			return
		}
		it := &app.items[pid][i]
		subs := it.SubTodos[:0]
		for _, st := range it.SubTodos {
			if st.ID != subID {
				subs = append(subs, st)
			}
		}
		it.SubTodos = subs
		saveProject(pid)
		renderList()
		return
	}
	disarmDelete()
	app.armedID = key
	app.armedEl = elem
	elem.AddClass("armed")
	elem.SetText("√")
	app.armedTmr = app.gw.SetTimer(10000, func() { disarmDelete() })
}

// addDraftSub 待办对话框：添加一条子待办到暂存列表
func addDraftSub() {
	text := strings.TrimSpace(app.gw.GetElementValue("todo-sub-input"))
	if text == "" {
		return
	}
	app.draftSubs = append(app.draftSubs, SubTodo{ID: newID(), Text: text})
	setProgValue("todo-sub-input", "")
	renderDraftSubs()
}

// renderDraftSubs 渲染待办对话框的子待办暂存列表
func renderDraftSubs() {
	el := app.gw.GetElementById("todo-subs")
	if el == nil {
		return
	}
	if len(app.draftSubs) == 0 {
		el.SetHtml(`<div class="prob-empty">暂无子待办</div>`)
		return
	}
	var sb strings.Builder
	for i, st := range app.draftSubs {
		sb.WriteString(`<div class="sub-edit-row">` +
			`<span class="sub-edit-idx">` + fmt.Sprint(i+1) + `.</span>` +
			`<span class="sub-edit-text">` + html.EscapeString(st.Text) + `</span>` +
			`<div class="link-edit-del" data-act="sub-del-draft" data-sub="` + st.ID + `">×</div></div>`)
	}
	el.SetHtml(sb.String())
}

// ---------- 问题排查 ----------

// toggleProbResolved 翻转问题解决状态
func toggleProbResolved(id string) {
	pr := app.findProb(id)
	if pr == nil {
		return
	}
	pr.Resolved = !pr.Resolved
	if pr.Resolved {
		now := time.Now()
		pr.ResolvedTime = &now
	} else {
		pr.ResolvedTime = nil
	}
	saveProblem(pr)
	renderList()
}

// handleProbDelete 两步确认删除问题（删除其独立存储文件）
func handleProbDelete(id string, elem *gohl.Element) {
	key := "prob:" + id
	if app.armedID == key {
		disarmDelete()
		if pr := app.findProb(id); pr != nil {
			deleteProblemFile(pr.ID)
		}
		app.probExpanded[id] = false
		rescanProjects()
		renderList()
		return
	}
	disarmDelete()
	app.armedID = key
	app.armedEl = elem
	elem.AddClass("armed")
	elem.SetText("√")
	app.armedTmr = app.gw.SetTimer(10000, func() { disarmDelete() })
}

// handleLogDelete 两步确认删除纪实条目
func handleLogDelete(probID, entryID string, elem *gohl.Element) {
	key := "log:" + probID + ":" + entryID
	if app.armedID == key {
		disarmDelete()
		if pr := app.findProb(probID); pr != nil {
			log := pr.Log[:0]
			for _, e := range pr.Log {
				if e.ID != entryID {
					log = append(log, e)
				}
			}
			pr.Log = log
			saveProblem(pr)
		}
		renderList()
		return
	}
	disarmDelete()
	app.armedID = key
	app.armedEl = elem
	elem.AddClass("armed")
	elem.SetText("√")
	app.armedTmr = app.gw.SetTimer(10000, func() { disarmDelete() })
}

// ---------- 删除（两步确认） ----------

func handleDelete(id string, elem *gohl.Element) {
	if app.armedID == id {
		// 第二次点击：执行删除
		disarmDelete()
		if pid, i := app.findItemPos(id); i >= 0 {
			app.items[pid] = append(app.items[pid][:i], app.items[pid][i+1:]...)
			saveProject(pid)
		}
		renderList()
		return
	}
	disarmDelete()
	app.armedID = id
	app.armedEl = elem
	elem.AddClass("armed")
	elem.SetText("√")
	app.armedTmr = app.gw.SetTimer(10000, func() { disarmDelete() })
}

func disarmDelete() {
	if app.armedEl != nil {
		app.armedEl.RemoveClass("armed")
		app.armedEl.SetText("×")
		app.armedEl = nil
	}
	if app.armedTmr != 0 {
		app.gw.KillTimer(app.armedTmr)
		app.armedTmr = 0
	}
	app.armedID = ""
}

// ---------- 右键菜单（删除走二次确认） ----------

const (
	cmEdit    = 10 // 编辑
	cmDelete  = 11 // 删除
	cmPin     = 12 // 记事置顶切换
	cmResolve = 13 // 问题已解决切换
	cmAddLog  = 14 // 问题添加纪实
	cmConvert = 15 // 记事↔待办相互转换
	cmProjPin = 16 // 记事仅项目内置顶切换
)

// onMouseDown 鼠标按下：左键按在子界面拖拉把手 → 开始缩放；右键记录目标卡片 ID，等松开后再弹菜单
// （在按下时弹 TrackPopupMenu 会被随后的松开事件立刻关掉）
func onMouseDown(elem *gohl.Element, params *gohl.MouseParams) bool {
	if params == nil {
		return false
	}
	// 左键按在拖拉把手 → 缩放；按在标题栏 → 移动位置
	if params.ButtonState&gohl.MAIN_MOUSE_BUTTON != 0 {
		if kind, ok := attrOrParent(elem, "data-grip"); ok {
			startDlgDrag(kind)
			return true
		}
		if kind, ok := attrOrParent(elem, "data-move"); ok {
			startDlgMove(kind)
			return true
		}
	}
	if params.ButtonState&gohl.PROP_MOUSE_BUTTON == 0 {
		return false
	}
	app.pendingRightID = ""
	if elem == nil {
		return false
	}
	card := findCardElement(elem)
	if card == nil {
		return false
	}
	if id, ok := card.Attr("data-id"); ok && id != "" {
		app.pendingRightID = id
	}
	return true
}

// onMouseUp 右键松开：真正弹出卡片菜单
// 必须在本线程（主线程）同步调用：TrackPopupMenu 的模态循环要求当前线程拥有窗口，
// 且 forceForegroundWindow 用的是主线程 ID，放到 goroutine 里会置前失败、菜单立即消失。
func onMouseUp(elem *gohl.Element, params *gohl.MouseParams) bool {
	if app.pendingRightID == "" {
		return false
	}
	id := app.pendingRightID
	app.pendingRightID = ""
	showCardMenu(id)
	return true
}

// findCardElement 从当前元素向上找所属卡片（最多 10 层）
func findCardElement(elem *gohl.Element) *gohl.Element {
	e := elem
	for i := 0; e != nil && i < 10; i++ {
		if cls, ok := e.Attr("class"); ok {
			for _, c := range strings.Fields(cls) {
				if c == "card" {
					return e
				}
			}
		}
		e = e.Parent()
	}
	return nil
}

// showCardMenu 在光标处弹出卡片右键菜单；删除会弹确认框二次确认
func showCardMenu(id string) {
	hwnd := uintptr(app.gw.GetHwnd())
	menu, _, _ := syscall.SyscallN(procCreatePopupMenu.Addr())
	if menu == 0 {
		return
	}
	if pr := app.findProb(id); pr != nil {
		appendMenuItem(menu, mfString, cmAddLog, "添加纪实")
		appendMenuItem(menu, mfString, cmEdit, "编辑档案")
		label := "标记为已解决"
		if pr.Resolved {
			label = "标记为未解决"
		}
		appendMenuItem(menu, mfString, cmResolve, label)
	} else if it := app.findItem(id); it != nil {
		appendMenuItem(menu, mfString, cmEdit, "编辑")
		if it.Type == TypeNote {
			label := "置顶"
			if it.Pinned {
				label = "取消置顶"
			}
			appendMenuItem(menu, mfString, cmPin, label)
			projLabel := "仅项目内置顶"
			if it.ProjPinned {
				projLabel = "取消仅项目内置顶"
			}
			appendMenuItem(menu, mfString, cmProjPin, projLabel)
			appendMenuItem(menu, mfString, cmConvert, "转为待办")
		} else {
			appendMenuItem(menu, mfString, cmConvert, "转为记事")
		}
	} else {
		syscall.SyscallN(procDestroyMenu.Addr(), menu)
		return
	}
	syscall.SyscallN(procAppendMenu.Addr(), menu, mfSeparator, 0, 0)
	appendMenuItem(menu, mfString, cmDelete, "删除")

	var pt struct{ X, Y int32 }
	syscall.SyscallN(procGetCursorPos.Addr(), uintptr(unsafe.Pointer(&pt)))
	forceForegroundWindow(hwnd, 300) // 菜单需要窗口在前台，否则一出现就被关掉
	cmd, _, _ := syscall.SyscallN(procTrackPopupMenu.Addr(),
		menu, tpmRightClick|tpmReturnCmd,
		uintptr(uint32(pt.X)), uintptr(uint32(pt.Y)), 0, hwnd, 0)
	syscall.SyscallN(procDestroyMenu.Addr(), menu)

	switch cmd {
	case cmEdit:
		hideAllPanels()
		if pr := app.findProb(id); pr != nil {
			openProbDialog(id)
		} else if it := app.findItem(id); it != nil {
			if it.Type == TypeTodo {
				openTodoDialog(id)
			} else {
				openNoteDialog(id)
			}
		}
	case cmAddLog:
		openLogDialog(id, "")
	case cmResolve:
		toggleProbResolved(id)
	case cmPin:
		togglePin(id)
	case cmProjPin:
		toggleProjPin(id)
	case cmConvert:
		convertItem(id)
	case cmDelete:
		if !confirmBox(hwnd, "删除确认", "确定要删除这条记录吗？") {
			return
		}
		doDelete(id)
	}
}

// doDelete 删除记录或问题（右键菜单确认后调用）
func doDelete(id string) {
	if pr := app.findProb(id); pr != nil {
		deleteProblemFile(pr.ID)
		delete(app.probExpanded, id)
		rescanProjects()
		renderList()
		return
	}
	if pid, i := app.findItemPos(id); i >= 0 {
		app.items[pid] = append(app.items[pid][:i], app.items[pid][i+1:]...)
		saveProject(pid)
		renderList()
	}
}

// applyConversion 纯字段变换：把 it 在「记事 ↔ 待办」之间转换，返回新值 + 反馈文案。
// 与 UI/存储解耦，便于单测。映射规则见 convertItem 注释。
func applyConversion(it Item) (Item, string) {
	switch it.Type {
	case TypeNote:
		// 记事 → 待办
		it.Type = TypeTodo
		it.Pinned = false
		it.ProjPinned = false
		it.Urgent = false
		it.Low = false
		it.Done = false
		it.DoneTime = time.Time{}
		it.DueDate = ""
		it.DueTime = ""
		it.SubTodos = nil
		return it, "已转为待办"
	case TypeTodo:
		// 待办 → 记事：子待办并入正文，避免数据丢失
		if len(it.SubTodos) > 0 {
			var b strings.Builder
			b.WriteString(strings.TrimRight(it.Text, "\n"))
			for _, st := range it.SubTodos {
				mark := "☐"
				if st.Done {
					mark = "☑"
				}
				b.WriteString("\n" + mark + " " + st.Text)
			}
			it.Text = b.String()
		}
		it.Type = TypeNote
		it.Urgent = false
		it.Low = false
		it.Done = false
		it.DoneTime = time.Time{}
		it.DueDate = ""
		it.DueTime = ""
		it.SubTodos = nil
		it.Pinned = false
		it.ProjPinned = false
		return it, "已转为记事"
	}
	return it, ""
}

// convertItem 记事 ↔ 待办 相互转换（右键菜单触发）。
//
// 通用保留字段：正文 Text、时间 Time、链接 Links、项目 ProjectID/ProjectIDs、ID 不变。
// 记事 → 待办：清除置顶；优先级重置为「普通」、未完成、无截止日期（不虚构截止日）。
// 待办 → 记事：清除完成状态/完成时间/优先级/截止日期；子待办并入正文避免丢失。
// 转换前二次确认说明会重置的字段，转换后底部 toast 反馈并刷新列表（分组位置随之变化）。
func convertItem(id string) {
	pid, i := app.findItemPos(id)
	if i < 0 {
		return
	}
	it := app.items[pid][i]
	hwnd := uintptr(app.gw.GetHwnd())
	var title, msg string
	if it.Type == TypeNote {
		title = "转为待办"
		msg = "确定把这条记事转为待办吗？\n\n" +
			"· 正文、时间、链接、项目号 保留\n" +
			"· 优先级重置为「普通」、标记为未完成\n" +
			"· 不含截止日期（可点开设置）\n" +
			"· 置顶状态清除"
	} else {
		title = "转为记事"
		msg = "确定把这条待办转为记事吗？\n\n" +
			"· 正文、时间、链接、项目号 保留\n" +
			"· 完成状态、优先级、截止日期 将清除"
		if len(it.SubTodos) > 0 {
			msg += "\n· 子待办（" + fmt.Sprint(len(it.SubTodos)) + " 条）会并入正文"
		}
	}
	if !confirmBox(hwnd, title, msg) {
		return
	}
	newIt, toast := applyConversion(it)
	if newIt.Type == it.Type {
		return
	}
	app.items[pid][i] = newIt
	saveProject(pid)
	renderList()
	showToast(toast)
}

// showToast 底部浮出提示，2.2 秒后自动消失（转换等操作的结果反馈）
func showToast(msg string) {
	el := app.gw.GetElementById("toast")
	if el == nil {
		return
	}
	el.SetText(msg)
	el.Show()
	if app.toastTmr != 0 {
		app.gw.KillTimer(app.toastTmr)
	}
	app.toastTmr = app.gw.SetTimer(2200, func() {
		if e := app.gw.GetElementById("toast"); e != nil {
			e.Hide()
		}
		app.toastTmr = 0
	})
}

// ---------- 对话框通用 ----------

// dlgKinds 五个子界面的 kind：本体 id = "dlg-"+kind，遮罩 id = "dlg-"+kind+"-mask"
var dlgKinds = []string{"note", "todo", "prob", "log", "proj", "ai"}

func showDialog(id string) {
	el := app.gw.GetElementById(id)
	if el != nil {
		el.Show()
	}
	// 应用用户上次拖拉记住的尺寸与位置（如 "dlg-note-mask" → "note"）
	kind := strings.TrimSuffix(strings.TrimPrefix(id, "dlg-"), "-mask")
	if kind == id || kind == "" {
		return
	}
	// 先按当前窗口尺寸约束大小：主窗口比子界面小时必须把子界面缩下来，
	// 否则底部的取消/保存按钮落在窗口外，既看不到也点不到
	fitDialogToWindow(kind)
	if _, ok := app.data.DlgPositions[kind]; ok {
		// 拖过位置：保持用户拖好的位置，只钳制到完整可见
		// （HTMLayout 对 fixed + left:50% + 负 margin 的居中支持不完善，
		// 位置一律显式计算 left/top，避免偏右/偏下）
		applyDlgPos(kind)
		return
	}
	centerDialog(id)
}

// centerDialog 把对话框在窗口客户区内显式居中（替代 CSS left:50% + 负 margin）
func centerDialog(id string) {
	// 传进来的可能是遮罩 id（"dlg-note-mask"）也可能是本体 id（"dlg-note"）
	kind := strings.TrimPrefix(strings.TrimSuffix(id, "-mask"), "dlg-")
	el := app.gw.GetElementById("dlg-" + kind)
	if el == nil {
		return
	}
	cw, ch := getClientSize(uintptr(app.gw.GetHwnd()))
	if cw <= 0 || ch <= 0 {
		return
	}
	// 先强制测量一次（对话框刚 Show 出来时可能还没布局，BorderBoxSize 会是 0）
	el.Update(true, true, true, true, true)
	// 必须用外框（BorderBoxSize = 内容盒 + padding + border）：HTMLayout 不支持
	// box-sizing，用 ContentBoxSize 居中会把对话框整体偏左上约半个 padding
	ow, oh := dialogOuterSize(kind)
	if ow <= 0 || oh <= 0 {
		// 仍测不出来：用目标尺寸 + 外框差值兜底，保证至少能居中
		w, h := dlgTargetSize(kind)
		chrW, chrH := dialogChrome(kind)
		ow, oh = w+chrW, h+chrH
	}
	if ow <= 0 || oh <= 0 {
		return
	}
	left := (cw - ow) / 2
	top := (ch - oh) / 2
	if left < dlgMargin {
		left = dlgMargin
	}
	if top < dlgMargin {
		top = dlgMargin
	}
	el.SetStyle("left", fmt.Sprint(left)+"px")
	el.SetStyle("top", fmt.Sprint(top)+"px")
	// 清掉 CSS 的 margin-left/margin-top（否则会再偏移一次）
	el.SetStyle("margin-left", "0px")
	el.SetStyle("margin-top", "0px")
	el.Update(true, true, true, true, true)
}

// dialogOuterSize 对话框外框（border box）宽高 = CSS width/height + padding + border
func dialogOuterSize(kind string) (int, int) {
	el := app.gw.GetElementById("dlg-" + kind)
	if el == nil {
		return 0, 0
	}
	return el.BorderBoxSize()
}

// dialogChrome 对话框外框比内容盒多出的宽高（padding + border）。
// 实测取值而不是写死：改了 .dlg 的 padding 也不会算错。
func dialogChrome(kind string) (int, int) {
	el := app.gw.GetElementById("dlg-" + kind)
	if el == nil {
		return dlgChromeW, dlgChromeH
	}
	bw, bh := el.BorderBoxSize()
	cw, ch := el.ContentBoxSize()
	if bw <= cw || bh <= ch || cw <= 0 {
		return dlgChromeW, dlgChromeH
	}
	return bw - cw, bh - ch
}

// dlgChromeW/H dialogChrome 测不出来时的兜底值（.dlg: padding 10px 14px + border 1px）
const (
	dlgChromeW = 30
	dlgChromeH = 22
)

// clampInt 把 v 夹进 [lo, hi]（hi < lo 时以 lo 为准）
func clampInt(v, lo, hi int) int {
	if hi < lo {
		hi = lo
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// fitVisibleDialog 窗口尺寸变化后，把当前打开的子界面重新约束进客户区。
func fitVisibleDialog() {
	for _, kind := range dlgKinds {
		if dialogVisible(kind) {
			fitDialogToWindow(kind)
			return
		}
	}
}

// dialogVisible 某个子界面是否正在显示（遮罩带 .show）
func dialogVisible(kind string) bool {
	return panelVisible(app.gw.GetElementById("dlg-" + kind + "-mask"))
}

// fitDialogToWindow 把子界面的「大小 + 位置」一起约束进窗口客户区。
//
// 修复的问题：子界面是 position:fixed 的固定像素尺寸，主窗口拖小以后它还那么大，
// 右/下边连同按钮一起跑到窗口外面，既看不见也拖不回来。
// 做法：
//  1. 算出窗口能放下的内容盒尺寸 = 客户区 - 外框 padding/border - 两侧留白；
//  2. 目标尺寸 = 用户记住的尺寸（没有则 CSS 默认），先夹进「窗口放得下的范围」，
//     再守拖拉下限；窗口比下限还小时只能按窗口来（此时内部 body 可滚动，
//     底部按钮行是固定的，不会被挤出去）；
//  3. 位置钳制到「完整落在客户区内」，不再允许只留 140px 标题在外面。
func fitDialogToWindow(kind string) {
	el := app.gw.GetElementById("dlg-" + kind)
	if el == nil {
		return
	}
	cw, ch := getClientSize(uintptr(app.gw.GetHwnd()))
	if cw <= 0 || ch <= 0 {
		return
	}
	// 正在拖把手改大小时不抢它的尺寸，只跟着钳位置
	dragging := app.dlgDrag != nil && app.dlgDrag.kind == kind && app.dlgDrag.mode == "size"
	if !dragging {
		el.Update(true, true, true, true, true) // 先测一次，chrome 与当前尺寸才准
		chrW, chrH := dialogChrome(kind)
		availW := cw - chrW - dlgMargin*2
		availH := ch - chrH - dlgMargin*2
		if availW < 0 {
			availW = 0
		}
		if availH < 0 {
			availH = 0
		}
		lim := dlgLimits[kind]
		w, h := dlgTargetSize(kind)
		minW := lim[0]
		if availW < minW {
			minW = availW
		}
		minH := lim[1]
		if availH < minH {
			minH = availH
		}
		maxW := lim[2]
		if availW < maxW {
			maxW = availW
		}
		maxH := lim[3]
		if availH < maxH {
			maxH = availH
		}
		w = clampInt(w, minW, maxW)
		h = clampInt(h, minH, maxH)
		if w > 0 && h > 0 {
			curW, curH := el.ContentBoxSize()
			if curW != w || curH != h {
				el.SetStyle("width", fmt.Sprint(w)+"px")
				el.SetStyle("height", fmt.Sprint(h)+"px")
				el.Update(true, true, true, true, true)
			}
		}
	}
	clampDlgPosInPlace(kind)
	// 用户没拖过位置的子界面：窗口尺寸变化后重新居中，
	// 否则窗口拉大以后它还贴在老位置（看起来像「没跟着走」）
	if _, saved := app.data.DlgPositions[kind]; !saved {
		if app.dlgDrag == nil || app.dlgDrag.kind != kind {
			centerDialog("dlg-" + kind)
		}
	}
}

// dlgTargetSize 子界面应有的内容盒尺寸：用户拖拉记住的优先，否则用默认值
func dlgTargetSize(kind string) (int, int) {
	if sz, ok := app.data.DlgSizes[kind]; ok && sz[0] > 0 && sz[1] > 0 {
		return sz[0], sz[1]
	}
	if d, ok := dlgDefaults[kind]; ok {
		return d[0], d[1]
	}
	return 0, 0
}

// clampDlgPosInPlace 位置超出客户区时把它拉回来（完整可见）
func clampDlgPosInPlace(kind string) {
	el := app.gw.GetElementById("dlg-" + kind)
	if el == nil {
		return
	}
	l, t := dlgPos(kind)
	nl, nt := clampDlgPos(kind, l, t)
	if nl == l && nt == t {
		return
	}
	el.SetStyle("left", fmt.Sprint(nl)+"px")
	el.SetStyle("top", fmt.Sprint(nt)+"px")
	el.Update(true, true, true, true, true)
}

// dlgPos 读取对话框当前的 left/top（边框盒坐标，与 SetStyle 同一坐标系）。
// 不能用 ContentViewBox：它返回内容盒坐标，比 style.left/top 多出
// padding + border，混用会让拖动时对话框跳一下并逐次累积偏移。
func dlgPos(kind string) (int, int) {
	el := app.gw.GetElementById("dlg-" + kind)
	if el == nil {
		return 0, 0
	}
	parse := func(key string) int {
		v, ok := el.Style(key)
		if !ok {
			return 0
		}
		n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimSpace(v), "px"))
		if err != nil {
			return 0
		}
		return n
	}
	return parse("left"), parse("top")
}

// clampDlgPos 限制对话框可移动范围：整个对话框都要留在客户区内。
// 窗口比对话框还小时 maxL/maxT 为负，退化成贴左上角（0,0），
// 此时对话框尺寸已经在 fitDialogToWindow 里被缩到窗口能放下，所以不会丢按钮。
func clampDlgPos(kind string, left, top int) (int, int) {
	cw, ch := getClientSize(uintptr(app.gw.GetHwnd()))
	if cw <= 0 || ch <= 0 {
		return left, top
	}
	ow, oh := dialogOuterSize(kind)
	if ow <= 0 || oh <= 0 {
		return left, top
	}
	maxL := cw - ow
	maxT := ch - oh
	if maxL < 0 {
		maxL = 0
	}
	if maxT < 0 {
		maxT = 0
	}
	return clampInt(left, 0, maxL), clampInt(top, 0, maxT)
}

// applyDlgPos 打开子界面时恢复用户上次拖动记住的位置；返回是否应用成功
func applyDlgPos(kind string) bool {
	pos, ok := app.data.DlgPositions[kind]
	if !ok {
		return false
	}
	el := app.gw.GetElementById("dlg-" + kind)
	if el == nil {
		return false
	}
	l, t := clampDlgPos(kind, pos[0], pos[1])
	el.SetStyle("left", fmt.Sprint(l)+"px")
	el.SetStyle("top", fmt.Sprint(t)+"px")
	el.SetStyle("margin-left", "0px")
	el.SetStyle("margin-top", "0px")
	el.Update(true, true, true, true, true)
	return true
}

// ---------- 子界面拖拉缩放（右下角把手） ----------

// dlgLimits 每个子界面内容盒的最小/最大尺寸
//
// kind: {minW, minH, maxW, maxH}
//
// 下限取得比较小：主窗口最小 468x480，扣掉外框与留白后只剩约 422x442，
// 下限必须小于它，否则小窗口里子界面永远放不进、按钮跑到窗口外。
// 真放不下时 fitDialogToWindow 会突破下限按窗口来，内部 body 可滚动兜底。
var dlgLimits = map[string][4]int{
	"note": {330, 250, 760, 860},
	"todo": {330, 300, 760, 940},
	"prob": {330, 250, 760, 860},
	"log":  {330, 190, 760, 760},
	"proj": {330, 220, 800, 900},
	"ai":   {360, 320, 900, 940},
}

// dlgDefaults 各子界面的默认内容盒尺寸（与 ui.html 里 #dlg-xxx 的 width/height 一致）。
// 没有记住的尺寸时用它，保证「窗口放大回去，子界面也恢复原来的大小」。
var dlgDefaults = map[string][2]int{
	"note": {440, 420},
	"todo": {440, 470},
	"prob": {440, 380},
	"log":  {440, 250},
	"proj": {440, 400},
	"ai":   {490, 620},
}

// dlgDragMS 拖拉跟随循环的定时器间隔
const dlgDragMS = 30

// startDlgDrag 按下拖拉把手：记录起点，进入定时器拖拉循环
func startDlgDrag(kind string) {
	el := app.gw.GetElementById("dlg-" + kind)
	if el == nil {
		return
	}
	// ContentBoxSize = CSS width/height（HTMLayout 无 box-sizing，style 即内容盒）
	w, h := el.ContentBoxSize()
	x, y := getCursorPos()
	app.dlgDrag = &dlgDragState{kind: kind, mode: "size", startX: x, startY: y, startW: w, startH: h}
	app.gw.SetTimer(dlgDragMS, dlgDragTick)
}

// startDlgMove 按下对话框标题栏：记录起点，进入定时器跟随循环改位置
func startDlgMove(kind string) {
	el := app.gw.GetElementById("dlg-" + kind)
	if el == nil {
		return
	}
	l, t := dlgPos(kind)
	x, y := getCursorPos()
	app.dlgDrag = &dlgDragState{kind: kind, mode: "move", startX: x, startY: y, startL: l, startT: t}
	app.gw.SetTimer(dlgDragMS, dlgDragTick)
}

// dlgDragTick 拖拉循环：size 跟随光标改宽高、move 跟随光标改位置；松手记住结果
func dlgDragTick() {
	d := app.dlgDrag
	if d == nil {
		return
	}
	if !isLButtonDown() {
		// 松手：记住本次尺寸或位置
		app.dlgDrag = nil
		el := app.gw.GetElementById("dlg-" + d.kind)
		if el != nil {
			if d.mode == "move" {
				if app.data.DlgPositions == nil {
					app.data.DlgPositions = map[string][2]int{}
				}
				l, t := dlgPos(d.kind)
				app.data.DlgPositions[d.kind] = [2]int{l, t}
			} else {
				if app.data.DlgSizes == nil {
					app.data.DlgSizes = map[string][2]int{}
				}
				w, h := el.ContentBoxSize()
				app.data.DlgSizes[d.kind] = [2]int{w, h}
			}
			save()
		}
		return
	}
	cx, cy := getCursorPos()
	el := app.gw.GetElementById("dlg-" + d.kind)
	if el == nil {
		app.dlgDrag = nil
		return
	}
	if d.mode == "move" {
		nl, nt := clampDlgPos(d.kind, d.startL+(cx-d.startX), d.startT+(cy-d.startY))
		el.SetStyle("left", fmt.Sprint(nl)+"px")
		el.SetStyle("top", fmt.Sprint(nt)+"px")
		el.Update(true, true, true, true, true)
		app.gw.SetTimer(dlgDragMS, dlgDragTick)
		return
	}
	// size：跟随光标算新内容盒尺寸，夹进「拖拉上下限 ∩ 窗口能放下的范围」
	lim := dlgLimits[d.kind]
	chrW, chrH := dialogChrome(d.kind)
	availW, availH := lim[2], lim[3]
	if cw, ch := getClientSize(uintptr(app.gw.GetHwnd())); cw > 0 && ch > 0 {
		// 放大时不许超出客户区（留 dlgMargin 边距），否则右边/下边的按钮又会跑到窗口外
		if a := cw - chrW - dlgMargin*2; a < availW {
			availW = a
		}
		if a := ch - chrH - dlgMargin*2; a < availH {
			availH = a
		}
	}
	minW, minH := lim[0], lim[1]
	if availW < minW {
		minW = availW
	}
	if availH < minH {
		minH = availH
	}
	nw := clampInt(d.startW+(cx-d.startX), minW, availW)
	nh := clampInt(d.startH+(cy-d.startY), minH, availH)
	if nw <= 0 || nh <= 0 {
		app.gw.SetTimer(dlgDragMS, dlgDragTick)
		return
	}
	el.SetStyle("width", fmt.Sprint(nw)+"px")
	el.SetStyle("height", fmt.Sprint(nh)+"px")
	el.Update(true, true, true, true, true)
	// 变大后如果右下角伸出窗口，把位置往回挪，保证整个子界面（含按钮）都看得见
	clampDlgPosInPlace(d.kind)
	app.gw.SetTimer(dlgDragMS, dlgDragTick)
}

func hideDialog(id string) {
	el := app.gw.GetElementById(id)
	if el != nil {
		el.Hide()
	}
}

// ---------- 记事对话框 ----------

// presetProjectsFromFilter 顶部筛选到具体项目时，新建记事/待办/问题默认带上该项目
// （筛选"全部/未指定/分类"时不预选；只对新增生效，编辑保持原项目不变）
func presetProjectsFromFilter() []string {
	fid := app.data.FilterProjectID
	if fid == "" || fid == FilterAll {
		return nil
	}
	if _, isCat := parseCatFilter(fid); isCat {
		return nil
	}
	if _, _, ok := app.data.findProjectFull(fid); ok {
		return []string{fid}
	}
	return nil
}

// presetCatFromFilter 预选项目后把分类同步为该项目的分类（候选面板按分类过滤）
func presetCatFromFilter(kind string) {
	ids := projIDsOf(kind)
	if len(ids) == 0 {
		return
	}
	cid := app.data.projectCategoryID(ids[0])
	switch kind {
	case "note":
		app.noteCatID = cid
	case "todo":
		app.todoCatID = cid
	case "prob":
		app.probCatID = cid
	}
}

func openNoteDialog(id string) {
	app.editing = id
	app.draftLinks = nil
	app.noteCatID = ""
	app.noteProjIDs = nil
	rescanProjects() // 分类/项目以磁盘文件为准
	if id == "" {
		app.noteProjIDs = presetProjectsFromFilter()
		presetCatFromFilter("note")
	}

	now := time.Now()
	noteDate, noteTime := now.Format("2006-01-02"), now.Format("15:04:05")
	setProgValue("note-text", "")
	setProgValue("note-proj-input", "")

	// 默认不置顶
	if el := app.gw.GetElementById("note-pin-on"); el != nil {
		el.RemoveClass("on")
	}
	if el := app.gw.GetElementById("note-pin-off"); el != nil {
		el.AddClass("on")
	}
	if el := app.gw.GetElementById("note-pin-proj"); el != nil {
		el.RemoveClass("on")
	}

	if id != "" {
		if it := app.findItem(id); it != nil {
			setProgValue("note-text", it.Text)
			app.noteCatID = app.data.projectCategoryID(it.ProjectID)
			app.noteProjIDs = itemProjects(*it)
			noteDate, noteTime = it.Time.Format("2006-01-02"), it.Time.Format("15:04:05")
			for _, l := range it.Links {
				app.draftLinks = append(app.draftLinks, l.Path)
			}
			if it.Pinned {
				if el := app.gw.GetElementById("note-pin-on"); el != nil {
					el.AddClass("on")
				}
				if el := app.gw.GetElementById("note-pin-off"); el != nil {
					el.RemoveClass("on")
				}
			} else if it.ProjPinned {
				if el := app.gw.GetElementById("note-pin-proj"); el != nil {
					el.AddClass("on")
				}
				if el := app.gw.GetElementById("note-pin-off"); el != nil {
					el.RemoveClass("on")
				}
			}
		}
	}
	refreshDateTimeInputs("note-time-row", "note-date", "note-time", noteDate, noteTime, "时间")
	app.gw.GetElementById("note-cat-label").SetText(catDisplayName(app.noteCatID))
	renderDraftLinks()
	renderProjSelection("note")
	// 下拉默认收起：项目面板仅在输入项目号（或按 ▼）时才展开
	hideDialog("note-cat-panel")
	hideDialog("note-proj-panel")
	showDialog("dlg-note-mask")
}

// refreshDateTimeInputs 重建日期/时刻输入行。
// 用文本框而非 type=date/time：HTMLayout 的日期控件选完值后读不回来
// （GET_TEXT_VALUE 不支持、value 属性又停留在初始值），只能改用可读写的文本框。
func refreshDateTimeInputs(rowID string, dateID, timeID, dateVal, timeVal, label string) {
	row := app.gw.GetElementById(rowID)
	if row == nil {
		return
	}
	row.SetHtml(`<div class="dlg-label">` + label + `</div>` +
		`<input id="` + dateID + `" type="text" class="dlg-input" style="width:118px;" value="` + dateVal + `"></input>` +
		`<input id="` + timeID + `" type="text" class="dlg-input" style="width:82px;margin-left:8px;" value="` + timeVal + `"></input>`)
}

// refreshDueInputs 重建待办完成日期行（日期 + 时刻），文本框格式
func refreshDueInputs(dateVal, timeVal string) {
	row := app.gw.GetElementById("todo-due-row")
	if row == nil {
		return
	}
	row.SetHtml(`<div class="dlg-label">完成日期</div>` +
		`<input id="todo-due" type="text" class="dlg-input" style="width:118px;" value="` + dateVal + `"></input>` +
		`<input id="todo-due-time" type="text" class="dlg-input" style="width:82px;margin-left:8px;" value="` + timeVal + `"></input>`)
}

func renderDraftLinks() {
	el := app.gw.GetElementById("note-links")
	if el == nil {
		return
	}
	if len(app.draftLinks) == 0 {
		el.SetHtml(`<div class="links-empty">暂未添加链接</div>`)
		return
	}
	var sb strings.Builder
	for _, p := range app.draftLinks {
		name := baseName(p)
		sb.WriteString(`<div class="link-edit-row" data-path="` + html.EscapeString(p) + `"><span class="link-edit-path">` + html.EscapeString(name) +
			`</span><div class="link-edit-del" data-act="link-del">×</div></div>`)
	}
	el.SetHtml(sb.String())
}

func addDraftLink(path string) {
	app.draftLinks = append(app.draftLinks, path)
	renderDraftLinks()
}

// renderTodoDraftLinks 待办对话框的暂存链接列表
func renderTodoDraftLinks() {
	el := app.gw.GetElementById("todo-links")
	if el == nil {
		return
	}
	if len(app.todoDraftLinks) == 0 {
		el.SetHtml(`<div class="links-empty">暂未添加链接</div>`)
		return
	}
	var sb strings.Builder
	for _, p := range app.todoDraftLinks {
		name := baseName(p)
		sb.WriteString(`<div class="link-edit-row" data-path="` + html.EscapeString(p) + `"><span class="link-edit-path">` + html.EscapeString(name) +
			`</span><div class="link-edit-del" data-act="link-del">×</div></div>`)
	}
	el.SetHtml(sb.String())
}

// currentLinkTarget 判断当前哪个对话框在最前（选文件按钮共用）
func currentLinkTarget() string {
	if el := app.gw.GetElementById("dlg-ai-mask"); el != nil && panelVisible(el) {
		return "ai"
	}
	if el := app.gw.GetElementById("dlg-log-mask"); el != nil && panelVisible(el) {
		return "log"
	}
	if el := app.gw.GetElementById("dlg-prob-mask"); el != nil && panelVisible(el) {
		return "prob"
	}
	if el := app.gw.GetElementById("dlg-todo-mask"); el != nil && panelVisible(el) {
		return "todo"
	}
	return "note"
}

// addDraftLinkTo 向指定对话框的暂存链接列表添加路径
func addDraftLinkTo(target, path string) {
	if path == "" {
		return
	}
	switch target {
	case "ai":
		if app.aiBusy {
			showToast("正在处理，请先停止或等待完成")
			return
		}
		key := strings.ToLower(filepath.Clean(path))
		for _, p := range app.aiAttachments {
			if strings.ToLower(filepath.Clean(p)) == key {
				renderAIAttachments()
				return
			}
		}
		app.aiAttachments = append(app.aiAttachments, path)
		renderAIAttachments()
	case "prob":
		app.probDraftLinks = append(app.probDraftLinks, path)
		renderProbDraftLinks()
	case "log":
		app.logDraftLinks = append(app.logDraftLinks, path)
		renderLogDraftLinks()
	case "todo":
		app.todoDraftLinks = append(app.todoDraftLinks, path)
		renderTodoDraftLinks()
	default:
		addDraftLink(path)
	}
}

// removeDraftLinkFrom 从指定对话框的暂存链接列表移除一行
func removeDraftLinkFrom(target string, elem *gohl.Element) {
	row := elem.SelectParent(".link-edit-row")
	if row == nil {
		return
	}
	p, ok := row.Attr("data-path")
	if !ok {
		return
	}
	removeStr := func(list []string) []string {
		out := list[:0]
		for _, dp := range list {
			if dp != p {
				out = append(out, dp)
			}
		}
		return out
	}
	switch target {
	case "ai":
		if app.aiBusy {
			showToast("正在处理，请先停止或等待完成")
			return
		}
		out := app.aiAttachments[:0]
		for _, dp := range app.aiAttachments {
			if dp != p {
				out = append(out, dp)
			}
		}
		app.aiAttachments = out
		renderAIAttachments()
	case "prob":
		app.probDraftLinks = removeStr(app.probDraftLinks)
		row.Detach()
		if len(app.probDraftLinks) == 0 {
			renderProbDraftLinks()
		}
	case "log":
		app.logDraftLinks = removeStr(app.logDraftLinks)
		row.Detach()
		if len(app.logDraftLinks) == 0 {
			renderLogDraftLinks()
		}
	case "todo":
		app.todoDraftLinks = removeStr(app.todoDraftLinks)
		row.Detach()
		if len(app.todoDraftLinks) == 0 {
			renderTodoDraftLinks()
		}
	default:
		app.draftLinks = removeStr(app.draftLinks)
		row.Detach()
		if len(app.draftLinks) == 0 {
			renderDraftLinks()
		}
	}
}

func saveNoteDialog() {
	text := strings.TrimSpace(app.gw.GetElementValue("note-text"))
	t := parseDateTime(inputValue("note-date"), inputValue("note-time"))

	if text == "" && len(app.draftLinks) == 0 {
		hideDialog("dlg-note-mask")
		return
	}

	var links []Link
	for _, p := range app.draftLinks {
		links = append(links, Link{Name: baseName(p), Path: p})
	}

	pinOn := func(id string) bool {
		el := app.gw.GetElementById(id)
		if el == nil {
			return false
		}
		cls, ok := el.Attr("class")
		if !ok {
			return false
		}
		for _, c := range strings.Fields(cls) {
			if c == "on" {
				return true
			}
		}
		return false
	}
	pinned := pinOn("note-pin-on")
	projPinned := pinOn("note-pin-proj")

	ids := resolveProjectInput("note")
	if app.editing != "" {
		if oldPID, i := app.findItemPos(app.editing); i >= 0 {
			it := app.items[oldPID][i]
			it.Text = text
			it.Time = t
			it.Links = links
			it.Pinned = pinned
			it.ProjPinned = projPinned
			setItemProjects(&it, ids)
			if oldPID == it.ProjectID {
				app.items[oldPID][i] = it
			} else {
				// 换了主项目：从旧项目移除、写入新项目，两个文件都落盘
				app.items[oldPID] = append(app.items[oldPID][:i], app.items[oldPID][i+1:]...)
				app.items[it.ProjectID] = append(app.items[it.ProjectID], it)
				saveProject(oldPID)
			}
			saveProject(it.ProjectID)
		}
	} else {
		it := Item{
			ID:         newID(),
			Type:       TypeNote,
			Text:       text,
			Links:      links,
			Time:       t,
			Pinned:     pinned,
			ProjPinned: projPinned,
		}
		setItemProjects(&it, ids)
		app.items[it.ProjectID] = append(app.items[it.ProjectID], it)
		saveProject(it.ProjectID)
	}
	hideDialog("dlg-note-mask")
	renderList()
}

// ---------- 待办对话框 ----------

// openTodoDialog 新增/编辑待办。默认完成日期 = 当天 17:00。支持子待办和附件链接。
func openTodoDialog(id string) {
	app.editing = id
	app.todoCatID = ""
	app.todoProjIDs = nil
	app.draftSubs = nil
	app.todoDraftLinks = nil
	rescanProjects() // 分类/项目以磁盘文件为准
	if id == "" {
		app.todoProjIDs = presetProjectsFromFilter()
		presetCatFromFilter("todo")
	}

	now := time.Now()
	tdDate, tdTime := now.Format("2006-01-02"), now.Format("15:04:05")
	dueDate, dueTime := now.Format("2006-01-02"), "17:00:00"
	setProgValue("todo-text", "")
	setProgValue("todo-proj-input", "")
	setProgValue("todo-sub-input", "")

	// 默认「普通」
	setTodoPriority("normal")

	if id != "" {
		if it := app.findItem(id); it != nil {
			setProgValue("todo-text", it.Text)
			app.todoCatID = app.data.projectCategoryID(it.ProjectID)
			app.todoProjIDs = itemProjects(*it)
			if it.DueDate != "" {
				dueDate = it.DueDate
			}
			dueTime = it.DueTime
			if dueTime == "" {
				dueTime = "17:00:00"
			} else if len(dueTime) == 5 {
				dueTime += ":00"
			}
			tdDate, tdTime = it.Time.Format("2006-01-02"), it.Time.Format("15:04:05")
			setTodoPriority(it.Priority())
			for _, st := range it.SubTodos {
				app.draftSubs = append(app.draftSubs, st)
			}
			for _, l := range it.Links {
				app.todoDraftLinks = append(app.todoDraftLinks, l.Path)
			}
		}
	}
	refreshDueInputs(dueDate, dueTime)
	refreshDateTimeInputs("todo-time-row", "todo-date", "todo-time", tdDate, tdTime, "时间")
	app.gw.GetElementById("todo-cat-label").SetText(catDisplayName(app.todoCatID))
	renderDraftSubs()
	renderTodoDraftLinks()
	renderProjSelection("todo")
	// 下拉默认收起：项目面板仅在输入项目号（或按 ▼）时才展开
	hideDialog("todo-cat-panel")
	hideDialog("todo-proj-panel")
	showDialog("dlg-todo-mask")
}

// setTodoPriority 待办优先级三选一："urgent" 紧急 | "normal" 普通 | "low" 非紧急
func setTodoPriority(p string) {
	on := map[string]bool{"urgent": false, "normal": false, "low": false}
	if _, ok := on[p]; ok {
		on[p] = true
	} else {
		on["normal"] = true
	}
	for id, active := range on {
		el := app.gw.GetElementById("todo-" + id)
		if el == nil {
			continue
		}
		if active {
			el.AddClass("on")
		} else {
			el.RemoveClass("on")
		}
	}
}

// pickedPriority 读取对话框当前选中的优先级
func pickedPriority() string {
	for _, id := range []string{"urgent", "normal", "low"} {
		el := app.gw.GetElementById("todo-" + id)
		if el == nil {
			continue
		}
		if cls, ok := el.Attr("class"); ok {
			for _, c := range strings.Fields(cls) {
				if c == "on" {
					return id
				}
			}
		}
	}
	return "normal"
}

func saveTodoDialog() {
	text := strings.TrimSpace(app.gw.GetElementValue("todo-text"))
	if text == "" && len(app.todoDraftLinks) == 0 {
		hideDialog("dlg-todo-mask")
		return
	}
	// 截止日期/时刻：文本框输入，规范化后保存（用户清空则等于取消截止日期）
	due := normDate(inputValue("todo-due"))
	dueTime := normTime(inputValue("todo-due-time"))
	if due != "" && dueTime == "" {
		dueTime = "17:00:00"
	}
	if due == "" {
		dueTime = ""
	}
	t := parseDateTime(inputValue("todo-date"), inputValue("todo-time"))

	prio := pickedPriority()
	urgent := prio == "urgent"
	low := prio == "low"

	var links []Link
	for _, p := range app.todoDraftLinks {
		links = append(links, Link{Name: baseName(p), Path: p})
	}

	ids := resolveProjectInput("todo")
	if app.editing != "" {
		if oldPID, i := app.findItemPos(app.editing); i >= 0 {
			it := app.items[oldPID][i]
			it.Text = text
			it.Time = t
			it.DueDate = due
			it.DueTime = dueTime
			it.Urgent = urgent
			it.Low = low
			it.Links = links
			it.SubTodos = app.draftSubs
			setItemProjects(&it, ids)
			if oldPID == it.ProjectID {
				app.items[oldPID][i] = it
			} else {
				app.items[oldPID] = append(app.items[oldPID][:i], app.items[oldPID][i+1:]...)
				app.items[it.ProjectID] = append(app.items[it.ProjectID], it)
				saveProject(oldPID)
			}
			saveProject(it.ProjectID)
		}
	} else {
		it := Item{
			ID:       newID(),
			Type:     TypeTodo,
			Text:     text,
			Time:     t,
			Urgent:   urgent,
			Low:      low,
			DueDate:  due,
			DueTime:  dueTime,
			SubTodos: app.draftSubs,
			Links:    links,
		}
		setItemProjects(&it, ids)
		app.items[it.ProjectID] = append(app.items[it.ProjectID], it)
		saveProject(it.ProjectID)
	}
	hideDialog("dlg-todo-mask")
	renderList()
}

// ---------- 项目管理对话框 ----------

func openProjDialog() {
	rescanProjects() // 分类/项目以磁盘文件为准，打开时刷新
	renderProjDialog()
	renderFilterPanel()
	renderList()
	showDialog("dlg-proj-mask")
}

// renderProjDialog 两级结构：分类标题 → 项目网格（每行固定 4 个）→ 行内添加框。
// 这里只做展示与新建；删除请直接删程序目录下对应的「分类-项目.json」文件。
// 点项目名右侧 ✎ 可编辑该项目别名（搜索/输入均可用别名命中）。
func renderProjDialog() {
	body := app.gw.GetElementById("proj-body")
	if body == nil {
		return
	}
	var sb strings.Builder
	idx := 0
	for _, c := range app.data.Categories {
		sb.WriteString(`<div class="proj-cat"><div class="proj-cat-head">` +
			`<div class="proj-cat-name">` + html.EscapeString(c.Name) + `</div>` +
			`<div class="proj-cat-count">` + fmt.Sprint(len(c.Projects)) + ` 个项目</div></div>`)
		if len(c.Projects) > 0 {
			// 每行固定 4 个：手工分组渲染，保证任何界面宽度下都是 4 列
			for row := 0; row < len(c.Projects); row += 4 {
				end := row + 4
				if end > len(c.Projects) {
					end = len(c.Projects)
				}
				sb.WriteString(`<div class="proj-row">`)
				for _, p := range c.Projects[row:end] {
					alias := strings.Join(app.data.aliasesOf(p.ID), "、")
					aliasHTML := ""
					if alias != "" {
						aliasHTML = `<span class="proj-item-alias">` + html.EscapeString(alias) + `</span>`
					}
					sb.WriteString(`<div class="proj-cell">` +
						`<span class="proj-item-name">` + html.EscapeString(p.Name) + `</span>` +
						aliasHTML +
						`<div class="proj-alias-btn" data-act="proj-alias-edit" data-id="` + html.EscapeString(p.ID) + `">✎</div></div>`)
				}
				// 行尾不足 4 个时补空位，保持网格对齐
				for i := end - row; i < 4; i++ {
					sb.WriteString(`<div class="proj-cell proj-cell-empty"></div>`)
				}
				sb.WriteString(`</div>`)
				// 该行里正在编辑别名的项目 → 行下插编辑器
				for _, p := range c.Projects[row:end] {
					if app.editingAliasPID == p.ID {
						sb.WriteString(renderAliasEditor(p))
					}
				}
			}
		}
		// 行内"在该分类下添加项目号"（添加即创建 分类-项目.json）
		inputID := fmt.Sprintf("proj-add-input-%d", idx)
		sb.WriteString(`<div class="proj-add-row"><span class="proj-add-label">新项目</span>` +
			`<input class="proj-add-input" id="` + inputID + `" type="text"></input>` +
			`<div class="btn-sm primary" data-act="proj-add-item" data-cat="` + html.EscapeString(c.Name) +
			`" data-input="` + inputID + `" style="width:56px;margin-left:8px;">添加</div></div>`)
		sb.WriteString(`</div>`)
		idx++
	}
	if idx == 0 {
		sb.WriteString(`<div class="proj-empty">还没有分类和项目<br/>在上方输入分类名 + 项目号创建</div>`)
	}
	body.SetHtml(sb.String())
	// 别名编辑器打开时把当前别名填进输入框（SetHtml 后元素是新的）
	if app.editingAliasPID != "" {
		if _, p, ok := app.data.findProjectFull(app.editingAliasPID); ok {
			setProgValue("proj-alias-input", strings.Join(app.data.aliasesOf(p.ID), "、"))
		}
	}
}

// renderAliasEditor 项目别名编辑行（项目下方展开）
func renderAliasEditor(p Project) string {
	return `<div class="proj-alias-edit">` +
		`<span class="proj-add-label">别名</span>` +
		`<input class="proj-add-input" id="proj-alias-input" type="text"></input>` +
		`<div class="btn-sm primary" data-act="proj-alias-save" data-id="` + html.EscapeString(p.ID) + `" style="width:56px;margin-left:8px;">保存</div>` +
		`<div class="btn-sm" data-act="proj-alias-cancel" style="width:56px;margin-left:6px;">取消</div>` +
		`<span class="proj-alias-tip">多个别名用 、 分隔；搜索/输入可用别名命中</span></div>`
}

// createProjectFile 界面上新建分类/项目 = 在程序目录创建「分类-项目.json」。
// 分类名里的 "-" 会替换为 "_"（文件名按第一个 "-" 拆分类与项目）。
func createProjectFile(catName, projName string) {
	id, ok := buildProjectID(catName, projName)
	if !ok {
		return
	}
	ensureProjectFile(id)
	rescanProjects()
	if el := app.gw.GetElementById("proj-new-cat"); el != nil {
		setProgValue("proj-new-cat", "")
	}
	if el := app.gw.GetElementById("proj-new-proj"); el != nil {
		setProgValue("proj-new-proj", "")
	}
	renderProjDialog()
	renderFilterPanel()
	renderList()
}

// ---------- 问题排查对话框 ----------

// openProbDialog 新增/编辑问题。档案文本 + 档案链接 + 分类/项目 + 时间。
func openProbDialog(id string) {
	app.editingProb = id
	app.probCatID = ""
	app.probProjIDs = nil
	app.probDraftLinks = nil
	rescanProjects() // 分类/项目以磁盘文件为准
	if id == "" {
		app.probProjIDs = presetProjectsFromFilter()
		presetCatFromFilter("prob")
	}

	now := time.Now()
	pDate, pTime := now.Format("2006-01-02"), now.Format("15:04:05")
	setProgValue("prob-name", "")
	setProgValue("prob-profile", "")
	setProgValue("prob-proj-input", "")

	if id != "" {
		if pr := app.findProb(id); pr != nil {
			setProgValue("prob-name", pr.Name)
			setProgValue("prob-profile", pr.ProfileText)
			app.probCatID = app.data.projectCategoryID(pr.ProjectID)
			app.probProjIDs = probProjects(*pr)
			pDate, pTime = pr.Time.Format("2006-01-02"), pr.Time.Format("15:04:05")
			for _, l := range pr.ProfileLinks {
				app.probDraftLinks = append(app.probDraftLinks, l.Path)
			}
		}
	}
	refreshDateTimeInputs("prob-time-row", "prob-date", "prob-time", pDate, pTime, "时间")
	app.gw.GetElementById("prob-cat-label").SetText(catDisplayName(app.probCatID))
	renderProbDraftLinks()
	renderProjSelection("prob")
	// 下拉默认收起：项目面板仅在输入项目号（或按 ▼）时才展开
	hideDialog("prob-cat-panel")
	hideDialog("prob-proj-panel")
	showDialog("dlg-prob-mask")
}

func renderProbDraftLinks() {
	el := app.gw.GetElementById("prob-links")
	if el == nil {
		return
	}
	if len(app.probDraftLinks) == 0 {
		el.SetHtml(`<div class="links-empty">暂未添加链接</div>`)
		return
	}
	var sb strings.Builder
	for _, p := range app.probDraftLinks {
		name := baseName(p)
		sb.WriteString(`<div class="link-edit-row" data-path="` + html.EscapeString(p) + `"><span class="link-edit-path">` + html.EscapeString(name) +
			`</span><div class="link-edit-del" data-act="prob-link-del">×</div></div>`)
	}
	el.SetHtml(sb.String())
}

// saveProbDialog 保存问题：新文件名 = 分类-项目-问题名称.json（改名/换项目 → 重建文件）
func saveProbDialog() {
	name := strings.TrimSpace(app.gw.GetElementValue("prob-name"))
	if name == "" {
		hideDialog("dlg-prob-mask")
		return
	}
	profile := strings.TrimSpace(app.gw.GetElementValue("prob-profile"))
	t := parseDateTime(inputValue("prob-date"), inputValue("prob-time"))
	ids := resolveProjectInput("prob")

	var links []Link
	for _, p := range app.probDraftLinks {
		links = append(links, Link{Name: baseName(p), Path: p})
	}

	if app.editingProb != "" {
		if pr := app.findProb(app.editingProb); pr != nil {
			oldID := pr.ID
			pr.Name = name
			pr.Time = t
			pr.ProfileText = profile
			pr.ProfileLinks = links
			setProbProjects(pr, ids)
			newID, ok := buildProblemID(pr.ProjectID, name)
			if !ok {
				hideDialog("dlg-prob-mask")
				return
			}
			if newID != oldID {
				// 文件名 = 身份：改名/换项目要重建文件
				pr.ID = newID
				if err := saveProblem(pr); err != nil {
					fmt.Println("保存问题失败:", err)
				}
				deleteProblemFile(oldID)
			} else {
				saveProblem(pr)
			}
		}
	} else {
		primary := ""
		if len(ids) > 0 {
			primary = ids[0]
		}
		newID, ok := buildProblemID(primary, name)
		if !ok {
			hideDialog("dlg-prob-mask")
			return
		}
		pr := Problem{
			ID: newID, Name: name, Time: t,
			ProfileText: profile, ProfileLinks: links,
		}
		setProbProjects(&pr, ids)
		if err := saveProblem(&pr); err != nil {
			fmt.Println("保存问题失败:", err)
		}
		app.probs = append(app.probs, pr)
	}
	hideDialog("dlg-prob-mask")
	app.editingProb = ""
	rescanProjects()
	renderList()
}

// ---------- 纪实条目对话框 ----------

// openLogDialog 给问题添加/编辑一条纪实
func openLogDialog(probID, entryID string) {
	app.logProbID = probID
	app.logEntryID = entryID
	app.logDraftLinks = nil

	now := time.Now()
	eDate, eTime := now.Format("2006-01-02"), now.Format("15:04:05")
	setProgValue("log-text", "")

	if entryID != "" {
		if pr := app.findProb(probID); pr != nil {
			for _, e := range pr.Log {
				if e.ID == entryID {
					setProgValue("log-text", e.Text)
					eDate, eTime = e.Time.Format("2006-01-02"), e.Time.Format("15:04:05")
					for _, l := range e.Links {
						app.logDraftLinks = append(app.logDraftLinks, l.Path)
					}
					break
				}
			}
		}
	}
	refreshDateTimeInputs("log-time-row", "log-date", "log-time", eDate, eTime, "时间")
	title := "添加纪实"
	if entryID != "" {
		title = "编辑纪实"
	}
	if el := app.gw.GetElementById("log-title"); el != nil {
		el.SetText(title)
	}
	renderLogDraftLinks()
	showDialog("dlg-log-mask")
}

func renderLogDraftLinks() {
	el := app.gw.GetElementById("log-links")
	if el == nil {
		return
	}
	if len(app.logDraftLinks) == 0 {
		el.SetHtml(`<div class="links-empty">暂未添加链接</div>`)
		return
	}
	var sb strings.Builder
	for _, p := range app.logDraftLinks {
		name := baseName(p)
		sb.WriteString(`<div class="link-edit-row" data-path="` + html.EscapeString(p) + `"><span class="link-edit-path">` + html.EscapeString(name) +
			`</span><div class="link-edit-del" data-act="log-link-del">×</div></div>`)
	}
	el.SetHtml(sb.String())
}

// saveLogDialog 保存纪实条目到问题的 Log 列表
func saveLogDialog() {
	text := strings.TrimSpace(app.gw.GetElementValue("log-text"))
	if text == "" && len(app.logDraftLinks) == 0 {
		hideDialog("dlg-log-mask")
		return
	}
	t := parseDateTime(inputValue("log-date"), inputValue("log-time"))
	var links []Link
	for _, p := range app.logDraftLinks {
		links = append(links, Link{Name: baseName(p), Path: p})
	}
	pr := app.findProb(app.logProbID)
	if pr == nil {
		hideDialog("dlg-log-mask")
		return
	}
	if app.logEntryID != "" {
		for i := range pr.Log {
			if pr.Log[i].ID == app.logEntryID {
				pr.Log[i].Text = text
				pr.Log[i].Time = t
				pr.Log[i].Links = links
				break
			}
		}
	} else {
		pr.Log = append(pr.Log, ProblemEntry{ID: newID(), Text: text, Links: links, Time: t})
	}
	saveProblem(pr)
	hideDialog("dlg-log-mask")
	app.probExpanded[pr.ID] = true // 新纪实后自动展开便于查看
	renderList()
}

// ---------- 工具 ----------

// uiTestHook 开发自测：按环境变量 WORKLOG_UI_TEST 启动即打开指定界面，便于截图验收。
// 不设置时为空操作，正常使用不受影响。
func uiTestHook() {
	switch strings.ToLower(os.Getenv("WORKLOG_UI_TEST")) {
	case "filter":
		onClick(app.gw.GetElementById("filter-btn"))
	case "date":
		onClick(app.gw.GetElementById("btn-date"))
	case "proj":
		openProjDialog()
	case "note":
		openNoteDialog("")
		debugLayout("note-open")
	case "ai-summary":
		openAIDialog()
		app.aiMode = "summary"
		renderAIDialog()
		debugLayout("ai-summary-open")
	case "todo":
		openTodoDialog("")
	case "noteproj":
		openNoteDialog("")
		renderProjOptions("note")
	case "projflow":
		// 验证项目号下拉交互：打开不展开 → 输入弹出 → 点选即确认收起 → 清空收起
		openNoteDialog("")
		debugLayout("projflow-open")
		setProgValue("note-proj-input", "1")
		onProjInputChanged("note")
		debugLayout("projflow-typed")
		if p := app.gw.GetElementById("note-proj-panel"); p != nil {
			var target *gohl.Element
			for _, it := range p.Select("[data-act=proj-pick]") {
				if v, ok := it.Attr("data-id"); ok && v != "" {
					target = it
					break
				}
			}
			if target != nil {
				onClick(target)
			}
		}
		debugLayout("projflow-picked")
		setProgValue("note-proj-input", "1")
		onProjInputChanged("note")
		setProgValue("note-proj-input", "")
		onProjInputChanged("note")
		debugLayout("projflow-cleared")
	case "todocat":
		openTodoDialog("")
		if p := app.gw.GetElementById("todo-cat-panel"); p != nil {
			p.SetHtml(buildCatPanelHTML(app.todoCatID))
			p.Show()
		}
	case "prob":
		openProbDialog("")
	case "ai":
		openAIDialog()
		debugLayout("ai-open")
	case "aisettings":
		app.aiMode = "settings"
		openAIDialog()
		debugLayout("ai-settings")
	case "aicreate":
		app.aiMode = "create"
		app.aiPending = []AIDraft{{
			Type: TypeTodo, Text: "周五前完成 124A 充电异常复测报告", Priority: "urgent",
			Date: time.Now().Format("2006-01-02"), Time: time.Now().Format("15:04:05"),
			DueDate: time.Now().AddDate(0, 0, 3).Format("2006-01-02"), DueTime: "17:00:00",
			ProjectIDs: []string{"研发-124"}, SubTodos: []string{"整理复测数据", "输出结论"},
		}}
		openAIDialog()
		debugLayout("ai-create")
	case "aisearch":
		app.aiMode = "search"
		app.aiRecords = map[string]SearchRecord{}
		for _, rec := range buildSearchRecords() {
			app.aiRecords[rec.ID] = rec
		}
		ids := []string{}
		for id := range app.aiRecords {
			ids = append(ids, id)
			if len(ids) == 2 {
				break
			}
		}
		app.aiSearch = &AISearchResponse{
			Result: AISearchResult{Answer: "这是界面验收用的搜索示例。实际结果由配置的模型根据本地记录生成。", RecordIDs: ids},
			Total:  len(app.aiRecords), SentCount: len(app.aiRecords),
		}
		openAIDialog()
		debugLayout("ai-search")
	case "problist":
		// 搜索定位到问题卡片并展开，便于截图验收
		app.filter.Keyword = "闪烁"
		setProgValue("search-input", "闪烁")
		for i := range app.probs {
			app.probExpanded[app.probs[i].ID] = true
		}
		renderList()
	case "log":
		if len(app.probs) > 0 {
			openLogDialog(app.probs[0].ID, "")
		}
	case "subtodo":
		openTodoDialog("")
		app.draftSubs = []SubTodo{{ID: newID(), Text: "子待办一"}, {ID: newID(), Text: "子待办二", Done: true}}
		renderDraftSubs()
	case "lowopen":
		// 展开非紧急待办分组（默认收纳，截图验收用）
		app.lowOpen = true
		renderList()
	case "lowbar":
		// 搜索定位到非紧急分组，验证收纳条（收起态）
		app.filter.Keyword = "归档"
		setProgValue("search-input", "归档")
		renderList()
	case "lowbaropen":
		app.lowOpen = true
		app.filter.Keyword = "归档"
		setProgValue("search-input", "归档")
		renderList()
	case "editnote":
		// 打开一条已有中文记事，验证回填正确（SetValue 中文长度 bug 回归）
		for _, its := range app.items {
			for _, it := range its {
				if it.Type == TypeNote && !it.Pinned {
					openNoteDialog(it.ID)
					return
				}
			}
		}
	case "edittodo":
		// 打开一条已有待办，验证三档优先级回填
		for _, its := range app.items {
			for _, it := range its {
				if it.Type == TypeTodo {
					openTodoDialog(it.ID)
					return
				}
			}
		}
	case "editprob":
		if len(app.probs) > 0 {
			openProbDialog(app.probs[0].ID)
		}
	}
}

func (a *appState) findItem(id string) *Item {
	if pid, i := a.findItemPos(id); i >= 0 {
		return &a.items[pid][i]
	}
	return nil
}

// inputValue 读取输入控件值：优先 value 属性（date/time 行为不支持
// GET_TEXT_VALUE，只能从属性读；文本/textarea 则走行为方法）。
func inputValue(id string) string {
	el := app.gw.GetElementById(id)
	if el == nil {
		return ""
	}
	// 文本框：ValueAsString(GET_TEXT_VALUE) 支持，读到的是当前实时输入值
	if v, err := el.ValueAsString(); err == nil && v != "" {
		return v
	}
	// 兜底：读 value 属性（type=date 的旧场景；现已统一改文本框）
	if v, ok := el.Attr("value"); ok && v != "" {
		return v
	}
	return ""
}

// setProgValue 程序化回填输入框（抑制 EDIT_VALUE_CHANGED 误触发自动弹候选面板）
func setProgValue(id, v string) {
	app.suppressEdit = true
	app.gw.SetElementValue(id, v)
	app.suppressEdit = false
}

// parseDateTime 合并 date + time 输入为 time.Time；无法识别时回退当前时间
func parseDateTime(dateVal, timeVal string) time.Time {
	d := normDate(dateVal)
	t := normTime(timeVal)
	if d == "" {
		d = time.Now().Format("2006-01-02")
	}
	if t == "" {
		t = time.Now().Format("15:04:05")
	}
	if parsed, err := time.ParseInLocation("2006-01-02 15:04:05", d+" "+t, time.Local); err == nil {
		return parsed
	}
	return time.Now()
}

// baseName 取路径最后一段作为显示名
func baseName(p string) string {
	p = strings.TrimRight(p, "\\/")
	if i := strings.LastIndexAny(p, "\\/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

// 防止未使用告警
var _ = sort.Strings
var _ = strconv.Itoa
