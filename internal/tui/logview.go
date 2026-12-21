package tui

import (
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/charmbracelet/x/ansi"

	"github.com/brettinternet/noon/internal/app"
)

type lineKind uint8

const (
	textLine lineKind = iota
	matchLine
	contextLine
	separatorLine
	partialLine
)

// logLine is one stored line prepared for display. Search results keep their
// grep-style line number prefix apart from the text so it can be styled.
type logLine struct {
	kind      lineKind
	timestamp string
	prefix    string
	text      string
	marks     [][]int // highlighted byte ranges in text
}

// logRow is the part of a line shown on one screen row.
type logRow struct {
	line, start, end int
}

// logRowCache holds the wrapped rows for the loaded log text, rebuilt only
// when the text, width, wrap mode, or search changes.
type logRowCache struct {
	built      bool
	version    int
	width      int
	wrap       bool
	search     string
	partial    bool
	timestamps bool
	lines      []logLine
	rows       []logRow
	matches    []int // first row of each matching line
}

func (m *Model) logRows() *logRowCache {
	cache := &m.logRowCache
	width := max(1, m.width)
	if cache.built && cache.version == m.logVersion && cache.width == width && cache.wrap == m.logWrap && cache.search == m.logSearch && cache.partial == m.logPartial && cache.timestamps == m.showLogTimestamps {
		return cache
	}
	*cache = logRowCache{built: true, version: m.logVersion, width: width, wrap: m.logWrap, search: m.logSearch, partial: m.logPartial, timestamps: m.showLogTimestamps}
	if m.logPartial && m.logText != "" {
		text := "earlier output is not loaded · g loads the start"
		if m.logSearch != "" {
			text = "earlier matches are not shown · a narrower pattern shows them"
		}
		cache.lines = append(cache.lines, logLine{kind: partialLine, text: text})
	}
	timeIndex := 0
	for _, raw := range splitLogLines(m.logText) {
		timestamp := ""
		separator := m.logSearch != "" && raw == "--"
		if m.showLogTimestamps {
			if separator {
				timestamp = app.LogTimestampLabel(nil)
			} else if timeIndex < len(m.logTimes) {
				timestamp = app.LogTimestampLabel(m.logTimes[timeIndex].Time)
			} else {
				timestamp = app.LogTimestampLabel(nil)
			}
		}
		if !separator {
			timeIndex++
		}
		cache.lines = append(cache.lines, m.parseLogLine(raw, timestamp))
	}
	for i, line := range cache.lines {
		if line.kind == matchLine {
			cache.matches = append(cache.matches, len(cache.rows))
		}
		breaks := []int{0}
		if m.logWrap && line.kind != partialLine {
			breaks = wrapText(line.text, max(1, width-len(line.prefix)-timestampPrefixWidth(line.timestamp)))
		}
		for j, start := range breaks {
			end := len(line.text)
			if j+1 < len(breaks) {
				end = breaks[j+1]
			}
			cache.rows = append(cache.rows, logRow{line: i, start: start, end: end})
		}
	}
	return cache
}

func (m *Model) parseLogLine(raw, timestamp string) logLine {
	if m.logSearch == "" {
		return logLine{timestamp: timestamp, text: logLineText(raw)}
	}
	if raw == "--" {
		return logLine{kind: separatorLine, timestamp: timestamp, text: "--"}
	}
	digits := 0
	for digits < len(raw) && raw[digits] >= '0' && raw[digits] <= '9' {
		digits++
	}
	if digits == 0 || digits == len(raw) || raw[digits] != ':' && raw[digits] != '-' {
		return logLine{timestamp: timestamp, text: logLineText(raw)}
	}
	line := logLine{kind: contextLine, timestamp: timestamp, prefix: raw[:digits+1], text: logLineText(raw[digits+1:])}
	if raw[digits] == ':' {
		line.kind = matchLine
		if m.searchRE != nil {
			for _, mark := range m.searchRE.FindAllStringIndex(line.text, -1) {
				if mark[1] > mark[0] {
					line.marks = append(line.marks, mark)
				}
			}
		}
	}
	return line
}

// logLayout splits the log screen into run header, body, and notice rows.
func (m *Model) logLayout() (header, body, notices int) {
	top, bottom := m.frame()
	available := m.height - top - bottom
	header = 1
	if available >= 10 {
		header = 3
		if hasRunResult(m.logRun) {
			header = 4
		}
	}
	if m.logNotice != "" {
		notices++
	}
	if m.followNotice {
		notices++
	}
	if available-header-notices < 3 {
		notices = 0
	}
	return header, max(1, available-header-notices), notices
}

func (m *Model) logBodyHeight() int {
	_, body, _ := m.logLayout()
	return body
}

func (m *Model) logBody(now time.Time) []string {
	header, height, notices := m.logLayout()
	rows := m.logHeader(now)[:header]
	if m.showResult {
		content := m.resultRows()
		scroll := clamp(m.resultScroll, 0, max(0, len(content)-height))
		for i := scroll; i < min(len(content), scroll+height); i++ {
			rows = append(rows, content[i])
		}
		for len(rows) < header+height {
			rows = append(rows, "")
		}
		if notices > 0 {
			rows = append(rows, m.logNoticeRows()...)
		}
		return rows
	}
	cache := m.logRows()
	maxScroll := max(0, len(cache.rows)-height)
	scroll := clamp(m.logScroll, 0, maxScroll)
	if m.autoScroll {
		scroll = maxScroll
	}
	if len(cache.rows) == 0 {
		rows = append(rows, fitSpans([]span{{" " + m.emptyLogText(), m.theme.faint}}, m.width, style{}, false))
	}
	current := -1
	if m.logSearch != "" && len(cache.matches) > 0 {
		current = cache.rows[cache.matches[clamp(m.matchCursor, 0, len(cache.matches)-1)]].line
	}
	for i := scroll; i < min(len(cache.rows), scroll+height); i++ {
		rows = append(rows, m.logRowText(cache, i, cache.rows[i].line == current))
	}
	for len(rows) < header+height {
		rows = append(rows, "")
	}
	if notices > 0 {
		rows = append(rows, m.logNoticeRows()...)
	}
	return rows
}

// logHeader shows the run path, status, facts, and log file above a rule.
func (m *Model) logHeader(now time.Time) []string {
	t := m.theme
	run := m.logRun
	icon, tone := m.statusIcon(run.Status)
	status := statusLabel(run.Status)
	if m.logOrphaned {
		icon, tone, status = "✗", t.failure, "orphaned"
	}
	title := append(m.breadcrumb("jobs", run.Job, fmt.Sprintf("run %d", run.ID)), span{"   " + icon + " " + status, tone})
	var sections []span
	if run.Log.HookOffset != nil {
		active := 0
		for i, section := range logSections {
			if section == m.logSection {
				active = i
			}
		}
		sections = m.tabs(logSections, active)
	}
	facts := []span{{" ", style{}}}
	for i, fact := range m.runFacts(run, now) {
		if i > 0 {
			facts = append(facts, span{" · ", t.faint})
		}
		facts = append(facts, fact)
	}
	// The log path ends in the run ID, so trim it from the left when space is short.
	path := m.homePath(logPath(run))
	if run.Log.Available {
		path += " · " + byteSize(m.logSize)
	}
	details := facts
	if room := m.width - spansWidth(facts) - 4; room >= 16 {
		details = append(details, span{"   " + truncateLeft(path, room), t.faint})
	}
	rows := []string{
		justify(m.width, style{}, title, sections),
		fitSpans(details, m.width, style{}, false),
	}
	if line, ok := m.resultLine(run); ok {
		rows = append(rows, line)
	}
	rows = append(rows, t.rule.render(strings.Repeat("─", max(0, m.width))))
	return rows
}

func hasRunResult(run app.Run) bool {
	return run.Result != nil || run.ResultStatus != ""
}

// resultText drops terminal control sequences and control characters from
// job-authored result fields, collapsing whitespace breaks to spaces for
// single-line display.
func resultText(text string) string {
	text = ansi.Strip(text)
	var out strings.Builder
	for _, r := range text {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			out.WriteByte(' ')
		case unicode.IsControl(r):
		default:
			out.WriteRune(r)
		}
	}
	return out.String()
}

// resultLine renders the single-line Result summary for the runs view detail
// and the log header, truncated to the window width.
func (m *Model) resultLine(run app.Run) (string, bool) {
	if !hasRunResult(run) {
		return "", false
	}
	t := m.theme
	spans := []span{{" Result  ", t.faint}}
	if run.Result != nil {
		spans = append(spans, span{resultText(run.Result.Summary), t.text})
		for _, count := range app.ResultCounts(run.Result) {
			spans = append(spans, span{" · " + count, t.muted})
		}
	} else {
		status := resultText(run.ResultStatus)
		if run.ResultError != "" {
			status += " (" + resultText(run.ResultError) + ")"
		}
		spans = append(spans, span{status, t.muted})
	}
	return fitSpans(spans, m.width, style{}, false), true
}

func (m *Model) severityStyle(severity string) (string, style) {
	t := m.theme
	switch severity {
	case "error":
		return "error", t.failure
	case "warn":
		return "warn", t.warning
	default:
		return "info", t.muted
	}
}

func (m *Model) wrapStyledLines(prefix string, text string, tone style) []string {
	prefixWidth := ansi.StringWidth(prefix)
	avail := max(1, m.width-prefixWidth)
	var rows []string
	for _, rawLine := range strings.Split(ansi.Strip(text), "\n") {
		clean := resultText(rawLine)
		if clean == "" {
			rows = append(rows, "")
			continue
		}
		breaks := wrapText(clean, avail)
		for i, start := range breaks {
			end := len(clean)
			if i+1 < len(breaks) {
				end = breaks[i+1]
			}
			rows = append(rows, fitSpans([]span{{prefix, style{}}, {clean[start:end], tone}}, m.width, style{}, false))
		}
	}
	return rows
}

// resultRows renders the full structured result view in place of the log body.
func (m *Model) resultRows() []string {
	t := m.theme
	run := m.logRun
	if run.Result == nil {
		if run.ResultStatus == "" {
			return []string{fitSpans([]span{{" No structured result", t.muted}}, m.width, style{}, false)}
		}
		rows := []string{fitSpans([]span{{" Result", t.strong}}, m.width, style{}, false)}
		status := resultText(run.ResultStatus)
		if run.ResultError != "" {
			status += " (" + resultText(run.ResultError) + ")"
		}
		return append(rows, m.wrapStyledLines(" ", status, t.muted)...)
	}
	res := run.Result
	rows := []string{fitSpans([]span{{" Summary", t.strong}}, m.width, style{}, false)}
	rows = append(rows, m.wrapStyledLines(" ", res.Summary, t.text)...)
	if len(res.Findings) > 0 {
		rows = append(rows, "", fitSpans([]span{{" Findings", t.strong}, {"  " + strconv.Itoa(len(res.Findings)), t.faint}}, m.width, style{}, false))
		for _, finding := range res.Findings {
			label, tone := m.severityStyle(finding.Severity)
			head := []span{{" ", style{}}, {fmt.Sprintf("%-5s", label), tone}, {"  " + resultText(finding.Title), t.text}}
			if finding.Location != "" {
				head = append(head, span{"  " + resultText(finding.Location), t.faint})
			}
			if spansWidth(head) <= m.width {
				rows = append(rows, fitSpans(head, m.width, style{}, false))
			} else {
				rows = append(rows, fitSpans([]span{{" ", style{}}, {fmt.Sprintf("%-5s", label), tone}, {"  " + resultText(finding.Title), t.text}}, m.width, style{}, false))
				if finding.Location != "" {
					rows = append(rows, m.wrapStyledLines("        ", finding.Location, t.faint)...)
				}
			}
			if finding.Detail != "" {
				rows = append(rows, m.wrapStyledLines("        ", finding.Detail, t.muted)...)
			}
		}
	}
	if len(res.Artifacts) > 0 {
		rows = append(rows, "", fitSpans([]span{{" Artifacts", t.strong}, {"  " + strconv.Itoa(len(res.Artifacts)), t.faint}}, m.width, style{}, false))
		for _, artifact := range res.Artifacts {
			line := []span{{" " + resultText(artifact.Label), t.text}}
			if artifact.Path != "" {
				line = append(line, span{"  " + resultText(artifact.Path), t.muted})
			}
			if artifact.URL != "" {
				line = append(line, span{"  " + resultText(artifact.URL), t.muted})
			}
			if spansWidth(line) <= m.width {
				rows = append(rows, fitSpans(line, m.width, style{}, false))
			} else {
				rows = append(rows, m.wrapStyledLines(" ", artifact.Label, t.text)...)
				if artifact.Path != "" {
					rows = append(rows, m.wrapStyledLines("   ", artifact.Path, t.muted)...)
				}
				if artifact.URL != "" {
					rows = append(rows, m.wrapStyledLines("   ", artifact.URL, t.muted)...)
				}
			}
		}
	}
	return rows
}

func (m *Model) logNoticeRows() []string {
	t := m.theme
	var rows []string
	if m.logNotice != "" {
		icon, tone := "◌", t.queued
		switch m.logNoticeTone {
		case toneError:
			icon, tone = "✗", t.failure
		case toneWarning:
			icon, tone = "▲", t.warning
		}
		head, tail, found := strings.Cut(m.logNotice, " · ")
		spans := []span{{" " + icon + " " + head, tone}}
		if found {
			spans = append(spans, span{"  " + tail, t.cmd})
		}
		rows = append(rows, fitSpans(spans, m.width, style{}, false))
	}
	if m.followNotice {
		rows = append(rows, fitSpans([]span{{" ▲ Following stops at 1 MiB; output past 1 MiB is shown when the run ends.", t.warning}}, m.width, style{}, false))
	}
	return rows
}

func (m *Model) emptyLogText() string {
	switch {
	case m.logSearch != "":
		return "No lines match /" + m.logSearch + "/"
	case m.logRun.Status == "queued" || activeRun(m.logRun) && !m.logOrphaned:
		return "Waiting for output…"
	case m.logSection == "hook":
		return "No hook output"
	case m.logSection == "job" && m.logRun.Log.HookOffset != nil:
		return "No job output · s shows the hook's output"
	}
	return "No output"
}

// logRowText renders one screen row. Log text is never padded, so rows copy
// cleanly; the current search match is the exception, filled to the edge.
func (m *Model) logRowText(cache *logRowCache, index int, current bool) string {
	t := m.theme
	row := cache.rows[index]
	line := cache.lines[row.line]
	switch line.kind {
	case partialLine:
		text, _ := clipSpans([]span{{"┄ " + line.text + " ┄", t.faint}}, m.width, style{})
		return text
	case separatorLine:
		if line.timestamp != "" {
			return t.faint.render(line.timestamp + " --")
		}
		return t.faint.render("--")
	}
	var spans []span
	if line.timestamp != "" {
		prefix := line.timestamp + " "
		if row.start > 0 {
			prefix = strings.Repeat(" ", timestampPrefixWidth(line.timestamp))
		}
		spans = append(spans, span{prefix, t.faint})
	}
	if line.prefix != "" {
		prefix, tone := line.prefix, t.faint
		if line.kind == matchLine {
			tone = t.accent
		}
		if row.start > 0 {
			prefix = strings.Repeat(" ", len(prefix))
		}
		spans = append(spans, span{prefix, tone})
	}
	spans = append(spans, markedSpans(line.text[row.start:row.end], line.marks, row.start, t.match)...)
	if current {
		return fitSpans(spans, m.width, t.current, false)
	}
	text, _ := clipSpans(spans, m.width, style{})
	return text
}

// markedSpans splits text into plain and highlighted spans. Marks are byte
// ranges in the whole line; offset is where text starts within that line.
func timestampPrefixWidth(timestamp string) int {
	if timestamp == "" {
		return 0
	}
	return app.LogTimestampWidth + 1
}

func markedSpans(text string, marks [][]int, offset int, highlight style) []span {
	var spans []span
	position := 0
	for _, mark := range marks {
		start, end := max(mark[0]-offset, position), min(mark[1]-offset, len(text))
		if end <= start {
			continue
		}
		if start > position {
			spans = append(spans, span{text[position:start], style{}})
		}
		spans = append(spans, span{text[start:end], highlight})
		position = end
	}
	if position < len(text) || len(spans) == 0 {
		spans = append(spans, span{text[position:], style{}})
	}
	return spans
}
