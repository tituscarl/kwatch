package tui

import (
	"context"
	"time"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/tituscarl/kwatch/internal/k8s"
	"github.com/tituscarl/kwatch/internal/update"
)

// Messages
type PodsUpdatedMsg struct{ Pods []k8s.PodInfo }
type DeploymentsUpdatedMsg struct{ Deployments []k8s.DeploymentInfo }
type EventsUpdatedMsg struct{ Events []k8s.EventInfo }
type MetricsUpdatedMsg struct{ Metrics map[string]k8s.PodMetrics }
type TickMsg time.Time
type ErrorMsg struct{ Err error }
type LogsRefreshMsg struct{}
type UpdateAvailableMsg struct{ Latest string }

const (
	tabOverview = iota
	tabPods
	tabDeployments
	tabEvents
)

var tabNames = []string{"Overview", "Pods", "Deployments", "Events"}

type App struct {
	client          *k8s.Client
	namespace       string
	allNamespaces   bool
	refreshInterval time.Duration
	version         string
	checkUpdate     func(context.Context, string) (string, error)

	activeTab      int
	header         HeaderModel
	statusbar      StatusBarModel
	overview       OverviewModel
	pods           PodsModel
	deployments    DeploymentsModel
	events         EventsModel
	detail         DetailModel
	showDetail     bool
	logs           LogsModel
	showLogs       bool
	lineDetail     LineDetailModel
	showLineDetail bool
	logsCancelFunc context.CancelFunc // cancel the follow stream
	logsCh         <-chan string      // channel for follow stream lines
	logsEpoch      int                // bumped on each follow start to discard stale stream messages
	podPicker      PodPickerModel
	showPodPicker  bool

	// Multi-pod log state
	multiPodLog  bool
	multiPodPods []k8s.PodInfo

	width      int
	height     int
	contentTop int // screen row where the content area starts; set in View
	err        error

	spinner  spinner.Model
	spinning bool // a spinner tick chain is in flight
}

func NewApp(client *k8s.Client, namespace string, allNS bool, refresh time.Duration, version string) *App {
	info := client.ClusterInfo()
	metricsAvail := client.MetricsAvailable()

	return &App{
		client:          client,
		namespace:       namespace,
		allNamespaces:   allNS,
		refreshInterval: refresh,
		version:         version,
		checkUpdate:     update.CheckLatest,
		header:          NewHeaderModel(info, namespace, allNS, version),
		overview:        NewOverviewModel(metricsAvail),
		pods:            NewPodsModel(allNS, metricsAvail),
		deployments:     NewDeploymentsModel(allNS),
		events:          NewEventsModel(),
		detail:          NewDetailModel(),
		logs:            NewLogsModel(),
		lineDetail:      NewLineDetailModel(),
		podPicker:       NewPodPickerModel(),
		spinner:         spinner.New(spinner.WithSpinner(spinner.MiniDot)),
	}
}

func (a *App) Init() tea.Cmd {
	a.spinning = true
	return tea.Batch(
		a.spinner.Tick,
		a.fetchPods(),
		a.fetchDeployments(),
		a.fetchEvents(),
		a.fetchMetrics(),
		a.tickCmd(),
		a.checkForUpdate(),
	)
}

// LatestVersion returns the newer release tag discovered during this session, or "".
func (a *App) LatestVersion() string {
	return a.header.latestVersion
}

func (a *App) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	// Animate only while something is loading; once nothing is, drop the
	// tick so an idle dashboard doesn't redraw 10x a second.
	if tick, ok := msg.(spinner.TickMsg); ok {
		if !a.isLoading() {
			a.spinning = false
			return a, nil
		}
		var cmd tea.Cmd
		a.spinner, cmd = a.spinner.Update(tick)
		spinnerFrame = a.spinner.View()
		return a, cmd
	}

	m, cmd := a.update(msg)
	// This message may have started a load (logs opened, pod picker
	// shown); restart the spinner if it went idle.
	if !a.spinning && a.isLoading() {
		a.spinning = true
		cmd = tea.Batch(cmd, a.spinner.Tick)
	}
	return m, cmd
}

// isLoading reports whether any visible view is waiting on its first data.
func (a *App) isLoading() bool {
	return !a.overview.loaded || !a.pods.loaded || !a.deployments.loaded || !a.events.loaded ||
		!a.pods.metricsLoaded ||
		(a.showLogs && a.logs.loading) ||
		(a.showPodPicker && a.podPicker.loading)
}

// spinnerFrame is the current spinner glyph, shared by every loading view.
// Bubble Tea runs Update and View on one goroutine, so a plain var is safe.
var spinnerFrame = spinner.MiniDot.Frames[0]

// loadingView is the placeholder a tab shows before its first fetch lands.
func loadingView(text string) string {
	return lipgloss.NewStyle().Padding(2, 4).Render(
		lipgloss.NewStyle().Foreground(colorPurple).Render(spinnerFrame) + " " +
			lipgloss.NewStyle().Foreground(colorDimText).Render(text))
}

func (a *App) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd

	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		a.width = msg.Width
		a.height = msg.Height
		a.header.width = msg.Width
		a.statusbar.width = msg.Width
		contentHeight := a.contentHeight()
		a.pods.SetSize(msg.Width, contentHeight)
		a.deployments.SetSize(msg.Width, contentHeight)
		a.events.SetSize(msg.Width, contentHeight)
		a.overview.SetSize(msg.Width, contentHeight)
		a.detail.SetSize(msg.Width, contentHeight)
		a.logs.SetSize(msg.Width, contentHeight)
		a.lineDetail.SetSize(msg.Width, contentHeight)
		a.podPicker.SetSize(msg.Width, contentHeight)

	case tea.MouseWheelMsg:
		var k tea.KeyPressMsg
		switch msg.Button {
		case tea.MouseWheelUp:
			k = tea.KeyPressMsg{Code: tea.KeyUp}
		case tea.MouseWheelDown:
			k = tea.KeyPressMsg{Code: tea.KeyDown}
		default:
			return a, nil
		}
		// One wheel notch scrolls a few lines on whichever view has focus.
		const wheelLines = 3
		for i := 0; i < wheelLines; i++ {
			if cmd := a.scrollFocused(k); cmd != nil {
				cmds = append(cmds, cmd)
			}
		}

	// Drag over the logs view selects text; releasing copies it.
	case tea.MouseClickMsg:
		if msg.Button == tea.MouseLeft && a.showLogs && !a.showLineDetail {
			a.logs.StartSelect(msg.X, msg.Y-a.contentTop)
		}

	case tea.MouseMotionMsg:
		if a.showLogs && !a.showLineDetail {
			a.logs.DragSelect(msg.X, msg.Y-a.contentTop)
		}

	case tea.MouseReleaseMsg:
		if a.showLogs && !a.showLineDetail {
			if text, ok := a.logs.EndSelect(); ok {
				return a, tea.SetClipboard(text)
			}
		}

	case tea.KeyPressMsg:
		// If pod picker is open
		if a.showPodPicker {
			if key.Matches(msg, Keys.Escape) {
				a.showPodPicker = false
				a.statusbar.hidden = false
				return a, nil
			}
			if key.Matches(msg, Keys.Enter) {
				if a.podPicker.IsAllPodsSelected() {
					pods := a.podPicker.AllPods()
					if len(pods) == 0 {
						return a, nil
					}
					a.showPodPicker = false
					a.multiPodLog = true
					a.multiPodPods = pods
					a.logs.ShowMultiPod(a.podPicker.deploymentName, pods[0].Namespace, len(pods))
					a.showLogs = true
					return a, a.fetchLogs()
				} else if pod, ok := a.podPicker.SelectedPod(); ok {
					container := ""
					if len(pod.Containers) > 0 {
						container = pod.Containers[0].Name
					}
					a.showPodPicker = false
					a.multiPodLog = false
					a.multiPodPods = nil
					a.logs.Show(pod.Name, pod.Namespace, container)
					a.showLogs = true
					return a, a.fetchLogs()
				}
				return a, nil
			}
			a.podPicker.Update(msg)
			return a, nil
		}

		// Line-detail overlay sits above the logs view
		if a.showLineDetail {
			if key.Matches(msg, Keys.Escape) {
				a.showLineDetail = false
				return a, nil
			}
			var cmd tea.Cmd
			a.lineDetail, cmd = a.lineDetail.Update(msg)
			return a, cmd
		}

		// If logs view is open, handle keys
		if a.showLogs {
			if key.Matches(msg, Keys.Escape) {
				// If grep is active, cancel it first
				if a.logs.HasActiveFilter() {
					a.logs.CancelFilter()
					return a, nil
				}
				a.stopFollowing()
				a.showLogs = false
				a.multiPodLog = false
				a.multiPodPods = nil
				a.statusbar.hidden = false
				return a, nil
			}
			// Enter opens the full-line detail overlay (but not while typing a grep query)
			if key.Matches(msg, Keys.Enter) && !a.logs.filtering {
				if text, lineNum, podTag, ok := a.logs.SelectedLine(); ok {
					a.lineDetail.Show(text, lineNum, podTag)
					a.showLineDetail = true
				}
				return a, nil
			}
			// c copies the highlighted line via OSC 52, so it works over ssh too
			if msg.String() == "c" && !a.logs.filtering {
				if text, _, _, ok := a.logs.SelectedLine(); ok {
					return a, tea.SetClipboard(text)
				}
				return a, nil
			}
			prevFollowing := a.logs.following
			prevSince := a.logs.sinceHours
			a.logs = a.logs.Update(msg)
			// Handle follow mode toggle
			if a.logs.following != prevFollowing {
				if a.logs.following {
					return a, a.startFollowing()
				}
				a.stopFollowing()
			}
			// Time window changed — refetch with the new bounds
			if a.logs.sinceHours != prevSince {
				return a, a.fetchLogs()
			}
			return a, nil
		}

		// If detail view is open, handle escape
		if a.showDetail {
			if key.Matches(msg, Keys.Escape) {
				a.showDetail = false
				return a, nil
			}
			a.detail, _ = a.detail.Update(msg)
			return a, nil
		}

		// If actively typing in a filter, send all keys to the tab
		if a.isFiltering() {
			cmds = append(cmds, a.updateActiveTab(msg))
		} else if key.Matches(msg, Keys.Escape) && a.hasActiveFilter() {
			// Clear the active filter
			cmds = append(cmds, a.updateActiveTab(msg))
		} else {
			switch {
			case key.Matches(msg, Keys.Quit):
				a.stopFollowing()
				return a, tea.Quit
			case key.Matches(msg, Keys.Tab1):
				a.activeTab = tabOverview
			case key.Matches(msg, Keys.Tab2):
				a.activeTab = tabPods
			case key.Matches(msg, Keys.Tab3):
				a.activeTab = tabDeployments
			case key.Matches(msg, Keys.Tab4):
				a.activeTab = tabEvents
			case key.Matches(msg, Keys.NextTab):
				a.activeTab = (a.activeTab + 1) % len(tabNames)
			case key.Matches(msg, Keys.PrevTab):
				a.activeTab = (a.activeTab - 1 + len(tabNames)) % len(tabNames)
			case key.Matches(msg, Keys.Enter):
				cmds = append(cmds, a.handleEnter())
			case key.Matches(msg, Keys.Logs):
				cmds = append(cmds, a.handleLogs())
			default:
				cmds = append(cmds, a.updateActiveTab(msg))
			}
		}

	case PodsUpdatedMsg:
		a.pods.UpdatePods(msg.Pods)
		a.overview.UpdatePods(msg.Pods)
		a.deployments.UpdateResourceStats(msg.Pods, a.pods.metrics, a.pods.metricsLoaded)
		a.statusbar.lastRefresh = time.Now()
		a.statusbar.err = nil

	case DeploymentsUpdatedMsg:
		a.deployments.UpdateDeployments(msg.Deployments)
		a.overview.UpdateDeployments(msg.Deployments)
		// Stats are keyed per deployment; rebuild them if pods got here first
		if a.pods.loaded {
			a.deployments.UpdateResourceStats(a.pods.pods, a.pods.metrics, a.pods.metricsLoaded)
		}

	case EventsUpdatedMsg:
		a.events.UpdateEvents(msg.Events)
		a.overview.UpdateEvents(msg.Events)

	case MetricsUpdatedMsg:
		a.pods.UpdateMetrics(msg.Metrics)
		a.deployments.UpdateResourceStats(a.pods.pods, msg.Metrics, true)
		a.overview.UpdateMetrics(msg.Metrics)

	case DeploymentPodsMsg:
		if msg.Err != nil {
			a.statusbar.err = msg.Err
		} else {
			a.podPicker.UpdatePods(msg.Pods)
		}

	case LogsUpdatedMsg:
		a.logs.UpdateLogs(msg.Content, msg.Err)

	case LogLineMsg:
		if msg.epoch == a.logsEpoch && a.showLogs && a.logs.following {
			a.logs.AppendLines(msg.Lines)
			// Continue reading the next batch from the same stream
			cmds = append(cmds, a.readLogLines(a.logsCh, msg.epoch))
		}

	case LogStreamEndedMsg:
		if msg.epoch == a.logsEpoch && a.showLogs && a.logs.following {
			a.logs.SetFollowing(false)
			if msg.Err != nil {
				a.logs.err = msg.Err
			}
		}

	case LogsRefreshMsg:
		if a.showLogs && !a.logs.following {
			cmds = append(cmds, a.fetchLogs())
		}

	case TickMsg:
		cmds = append(cmds,
			a.fetchPods(),
			a.fetchDeployments(),
			a.fetchEvents(),
			a.fetchMetrics(),
			a.tickCmd(),
		)
		// Refresh logs if open in snapshot mode
		if a.showLogs && !a.logs.following {
			cmds = append(cmds, a.fetchLogs())
		}

	case UpdateAvailableMsg:
		a.header.latestVersion = msg.Latest

	case ErrorMsg:
		a.err = msg.Err
		a.statusbar.err = msg.Err
	}

	return a, tea.Batch(cmds...)
}

func (a *App) View() tea.View {
	if a.width == 0 {
		v := tea.NewView(spinnerFrame + " Loading...")
		v.AltScreen = true
		v.MouseMode = tea.MouseModeCellMotion
		return v
	}

	header := a.header.View()
	tabs := a.renderTabs()

	var content string
	if a.showPodPicker {
		content = a.podPicker.View()
	} else if a.showLineDetail {
		content = a.lineDetail.View()
	} else if a.showLogs {
		content = a.logs.View()
	} else if a.showDetail {
		content = a.detail.View()
	} else {
		switch a.activeTab {
		case tabOverview:
			content = a.overview.View()
		case tabPods:
			content = a.pods.View()
		case tabDeployments:
			content = a.deployments.View()
		case tabEvents:
			content = a.events.View()
		}
	}

	// Pad content to fill available height
	contentHeight := a.contentHeight()
	contentLines := lipgloss.Height(content)
	if contentLines < contentHeight {
		content = content + lipgloss.NewStyle().Height(contentHeight-contentLines).Render("")
	}

	statusbar := a.statusbar.View()

	separator := lipgloss.NewStyle().
		Border(lipgloss.NormalBorder(), false, false, true, false).
		BorderForeground(colorSubtle).
		Width(a.width).
		Render("")

	// Screen row where the content area begins — mouse handlers use this to
	// translate absolute coordinates into view-relative ones.
	a.contentTop = lipgloss.Height(header) + lipgloss.Height(separator) + lipgloss.Height(tabs)

	result := lipgloss.JoinVertical(lipgloss.Left,
		header,
		separator,
		tabs,
		content,
		statusbar,
	)

	v := tea.NewView(result)
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion
	return v
}

func (a *App) renderTabs() string {
	var tabs []string
	for i, name := range tabNames {
		shortcut := lipgloss.NewStyle().Foreground(colorDimText).Render(string(rune('1' + i)))
		if i == a.activeTab {
			tabs = append(tabs, ActiveTabStyle.Render(shortcut+" "+name))
		} else {
			tabs = append(tabs, InactiveTabStyle.Render(shortcut+" "+name))
		}
	}
	row := lipgloss.JoinHorizontal(lipgloss.Top, tabs...)
	return TabBarStyle.Width(a.width).Render(row)
}

// isFiltering returns true only when the user is actively typing in a filter input.
func (a *App) isFiltering() bool {
	switch a.activeTab {
	case tabPods:
		return a.pods.filtering
	case tabDeployments:
		return a.deployments.filtering
	}
	return false
}

// hasActiveFilter returns true when a confirmed filter term is applied.
func (a *App) hasActiveFilter() bool {
	switch a.activeTab {
	case tabPods:
		return a.pods.filter != ""
	case tabDeployments:
		return a.deployments.filter != ""
	}
	return false
}

func (a *App) contentHeight() int {
	// total height minus header(6), separator(1), tab bar(2), status bar(1), some padding
	h := a.height - 11
	if h < 5 {
		h = 5
	}
	return h
}

func (a *App) handleEnter() tea.Cmd {
	switch a.activeTab {
	case tabPods:
		if pod, ok := a.pods.SelectedPod(); ok {
			a.detail.ShowPod(pod, a.pods.metrics)
			a.showDetail = true
		}
	case tabDeployments:
		if dep, ok := a.deployments.SelectedDeployment(); ok {
			a.detail.ShowDeployment(dep, a.pods.pods, a.pods.metrics)
			a.showDetail = true
		}
	}
	return nil
}

func (a *App) handleLogs() tea.Cmd {
	switch a.activeTab {
	case tabPods:
		pod, ok := a.pods.SelectedPod()
		if !ok {
			return nil
		}
		container := ""
		if len(pod.Containers) > 0 {
			container = pod.Containers[0].Name
		}
		a.logs.Show(pod.Name, pod.Namespace, container)
		a.showLogs = true
		a.statusbar.hidden = true
		return a.fetchLogs()

	case tabDeployments:
		dep, ok := a.deployments.SelectedDeployment()
		if !ok {
			return nil
		}
		a.podPicker.Show(dep.Name)
		a.showPodPicker = true
		a.statusbar.hidden = true
		return a.fetchDeploymentPods(dep.Namespace, dep.Name)
	}
	return nil
}

func (a *App) fetchDeploymentPods(namespace, name string) tea.Cmd {
	return func() tea.Msg {
		pods, err := a.client.ListDeploymentPods(namespace, name)
		if err != nil {
			return DeploymentPodsMsg{Err: err}
		}
		return DeploymentPodsMsg{Pods: pods}
	}
}

func (a *App) startFollowing() tea.Cmd {
	a.stopFollowing() // cancel any existing stream

	a.logsEpoch++
	epoch := a.logsEpoch

	ctx, cancel := context.WithCancel(context.Background())
	a.logsCancelFunc = cancel

	client := a.client
	namespace := a.logs.namespace

	var ch chan string
	if a.multiPodLog {
		ch = make(chan string, 100*len(a.multiPodPods))
		pods := a.multiPodPods
		go func() {
			_ = client.FollowMultiPodLogs(ctx, namespace, pods, 50, ch)
		}()
	} else {
		ch = make(chan string, 100)
		podName := a.logs.podName
		container := a.logs.container
		go func() {
			_ = client.FollowPodLogs(ctx, namespace, podName, container, 50, ch)
		}()
	}
	a.logsCh = ch

	// Return a cmd that reads one line at a time
	return a.readLogLines(ch, epoch)
}

func (a *App) readLogLines(ch <-chan string, epoch int) tea.Cmd {
	if ch == nil {
		return nil
	}
	return func() tea.Msg {
		// Block on first line
		line, ok := <-ch
		if !ok {
			return LogStreamEndedMsg{epoch: epoch}
		}
		// Drain all immediately available lines (non-blocking) into a batch
		batch := []string{line}
		for {
			select {
			case l, ok := <-ch:
				if !ok {
					// Channel closed, return what we have
					return LogLineMsg{epoch: epoch, Lines: batch}
				}
				batch = append(batch, l)
				if len(batch) >= 500 {
					// Cap batch size to keep UI responsive
					return LogLineMsg{epoch: epoch, Lines: batch}
				}
			default:
				// No more lines available right now
				return LogLineMsg{epoch: epoch, Lines: batch}
			}
		}
	}
}

func (a *App) stopFollowing() {
	if a.logsCancelFunc != nil {
		a.logsCancelFunc()
		a.logsCancelFunc = nil
	}
	a.logsCh = nil
}

func (a *App) fetchLogs() tea.Cmd {
	since := int64(a.logs.sinceHours) * 3600
	// With a time window, tail up to the viewer's buffer cap instead of the
	// usual 200 so the window isn't silently cut short.
	tail := int64(200)
	if since > 0 {
		tail = maxLogLines
	}
	if a.multiPodLog {
		pods := a.multiPodPods
		namespace := a.logs.namespace
		return func() tea.Msg {
			content, err := a.client.GetMultiPodLogs(namespace, pods, tail, since)
			return LogsUpdatedMsg{Content: content, Err: err}
		}
	}
	podName := a.logs.podName
	namespace := a.logs.namespace
	container := a.logs.container
	return func() tea.Msg {
		content, err := a.client.GetPodLogs(namespace, podName, container, tail, since)
		return LogsUpdatedMsg{Content: content, Err: err}
	}
}

// scrollFocused routes a synthetic up/down key to the view that currently has
// focus, following the same overlay precedence as View.
func (a *App) scrollFocused(k tea.KeyPressMsg) tea.Cmd {
	switch {
	case a.showPodPicker:
		a.podPicker.Update(k)
	case a.showLineDetail:
		a.lineDetail, _ = a.lineDetail.Update(k)
	case a.showLogs:
		// Don't scroll the buffer out from under someone typing a grep query.
		if !a.logs.filtering {
			a.logs = a.logs.Update(k)
		}
	case a.showDetail:
		a.detail, _ = a.detail.Update(k)
	default:
		return a.updateActiveTab(k)
	}
	return nil
}

func (a *App) updateActiveTab(msg tea.Msg) tea.Cmd {
	switch a.activeTab {
	case tabPods:
		return a.pods.Update(msg)
	case tabDeployments:
		return a.deployments.Update(msg)
	case tabEvents:
		return a.events.Update(msg)
	}
	return nil
}

// Data fetching commands (read-only)

func (a *App) fetchPods() tea.Cmd {
	return func() tea.Msg {
		pods, err := a.client.ListPods(a.namespace)
		if err != nil {
			return ErrorMsg{Err: err}
		}
		return PodsUpdatedMsg{Pods: pods}
	}
}

func (a *App) fetchDeployments() tea.Cmd {
	return func() tea.Msg {
		deps, err := a.client.ListDeployments(a.namespace)
		if err != nil {
			return ErrorMsg{Err: err}
		}
		return DeploymentsUpdatedMsg{Deployments: deps}
	}
}

func (a *App) fetchEvents() tea.Cmd {
	return func() tea.Msg {
		events, err := a.client.ListEvents(a.namespace)
		if err != nil {
			return ErrorMsg{Err: err}
		}
		return EventsUpdatedMsg{Events: events}
	}
}

func (a *App) fetchMetrics() tea.Cmd {
	return func() tea.Msg {
		metrics, err := a.client.GetPodMetrics(a.namespace)
		if err != nil {
			return ErrorMsg{Err: err}
		}
		return MetricsUpdatedMsg{Metrics: metrics}
	}
}

func (a *App) tickCmd() tea.Cmd {
	return tea.Tick(a.refreshInterval, func(t time.Time) tea.Msg {
		return TickMsg(t)
	})
}

func (a *App) checkForUpdate() tea.Cmd {
	if a.checkUpdate == nil || !update.IsValidVersion(a.version) {
		return nil
	}
	checkFn := a.checkUpdate
	version := a.version
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		latest, err := checkFn(ctx, version)
		if err != nil || latest == "" {
			return nil
		}
		return UpdateAvailableMsg{Latest: latest}
	}
}
