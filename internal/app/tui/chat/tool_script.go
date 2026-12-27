package chat

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/genai-io/sdk-go/pkg/agent/toolscript"
	"github.com/genai-io/tui-go/ansi"
	"github.com/genai-io/tui-go/theme"
)

const (
	maxCollapsedScriptLines  = 3
	maxCollapsedScriptOutput = 2
)

func parseToolScriptCode(input string) string {
	var params struct {
		Code string `json:"code"`
	}
	if json.Unmarshal([]byte(input), &params) != nil {
		return ""
	}
	return strings.TrimSpace(normalizeNewlines(params.Code))
}

func bgEscapePrefix(th *theme.Theme, bg theme.Color) string {
	const sentinel = "\x00"
	rendered := th.Style().Bg(bg).Render(sentinel)
	prefix, _, ok := strings.Cut(rendered, sentinel)
	if !ok {
		return ""
	}
	return prefix
}

func applySurfaceBg(styled, bgPrefix string) string {
	if bgPrefix == "" {
		return styled
	}
	return bgPrefix + strings.ReplaceAll(styled, "\x1b[0m", "\x1b[0m"+bgPrefix) + "\x1b[0m"
}

// renderToolScriptCard renders ToolScript (ES2023 JS in QuickJS Wasm) in the
// same visual language as renderShellCard:
//   - col-0 unified ● timeline dot
//   - full-width SurfaceBg syntax-highlighted JS code block with header tag,
//     3-line collapsed preview (full script on Ctrl+E / click), and summary badge
//   - quiet │ / └ rail below for live child calls or distilled return output
func (t *ToolCall) renderToolScriptCard(th *theme.Theme, cols int) []string {
	if cols <= 0 {
		cols = 80
	}
	code := parseToolScriptCode(t.call.Input)
	if code == "" {
		code = "// (empty script)"
	}

	cmdBg := th.SurfaceBg
	dotClr := th.Dim
	railClr := th.Border
	switch t.status {
	case ToolError:
		cmdBg = errorSurfaceBg(th)
		dotClr = th.Error
		railClr = th.Error
	case ToolAwaitingApproval:
		dotClr = th.Warning
		railClr = th.Warning
	}

	var rr *toolscript.RunResult
	var rawContent string
	if t.resultData != nil {
		rawContent = withoutRecall(t.resultData.Content)
		rr, _ = t.resultData.Details.(*toolscript.RunResult)
	}

	leftMargin := min(2, max(0, cols-2))
	rightMargin := min(2, max(0, cols-leftMargin-3))
	blockW := max(1, cols-leftMargin-rightMargin)
	innerPad := 1
	if blockW < 4 {
		innerPad = 0
	}
	cmdRoom := max(1, blockW-2*innerPad)
	effectiveOutW := max(1, cols-rightMargin)
	const outIndentW = 4 // "  │ " / "  └ "
	outRoom := max(1, effectiveOutW-outIndentW)

	highlighted := HighlightCodeBlock("js", code, th)
	bgPrefix := bgEscapePrefix(th, cmdBg)
	var allCodeLines []string
	for _, hl := range highlighted {
		if ansi.Strip(hl) == "" {
			allCodeLines = append(allCodeLines, "")
			continue
		}
		for _, wline := range ansi.Wrap(hl, cmdRoom) {
			allCodeLines = append(allCodeLines, wline)
		}
	}
	if len(allCodeLines) == 0 {
		allCodeLines = []string{""}
	}

	visibleCode := allCodeLines
	omittedCodeLabel := ""
	if !t.expanded && len(allCodeLines) > maxCollapsedScriptLines {
		visibleCode = allCodeLines[:maxCollapsedScriptLines]
		omitted := len(allCodeLines) - maxCollapsedScriptLines
		if omitted == 1 {
			omittedCodeLabel = "… +1 line"
		} else {
			omittedCodeLabel = fmt.Sprintf("… +%d lines", omitted)
		}
	}

	badgeText, badgeClr := t.toolScriptBadge(th, rr, rawContent)

	type blockRow struct {
		text  string
		width int
	}
	var blockRows []blockRow

	// Row 0: concise language/tool header + inline status/summary badge.
	headerLeft := "// ToolScript · js"
	headerStyled := th.Style().Fg(th.Dim).Bg(cmdBg).Italic().Render(headerLeft)
	headerW := ansi.Width(headerLeft)
	badgePlaced := false
	inlineSep := th.Style().Fg(th.Dim).Bg(cmdBg).Render(" · ")
	const inlineSepW = 3
	if badgeText != "" {
		avail := cmdRoom - headerW - inlineSepW
		if avail >= 6 {
			bText := ansi.Truncate(badgeText, avail, "…")
			headerStyled += inlineSep + th.Style().Fg(badgeClr).Bg(cmdBg).Render(bText)
			headerW += inlineSepW + ansi.Width(bText)
			badgePlaced = true
		}
	}
	blockRows = append(blockRows, blockRow{text: headerStyled, width: headerW})

	// Syntax-highlighted JS lines inside the SurfaceBg block.
	for _, cl := range visibleCode {
		plainW := ansi.Width(cl)
		if plainW > cmdRoom {
			cl = ansi.Truncate(cl, cmdRoom, "…")
			plainW = ansi.Width(cl)
		}
		blockRows = append(blockRows, blockRow{
			text:  applySurfaceBg(cl, bgPrefix),
			width: plainW,
		})
	}

	outRows, omittedOutLabel := t.toolScriptOutputRows(rawContent, outRoom)
	allowExpandHint := !t.dockedModal && t.status != ToolAwaitingApproval
	t.foldable = t.expanded || len(allCodeLines) > maxCollapsedScriptLines || omittedOutLabel != ""

	if omittedCodeLabel != "" {
		if omittedOutLabel == "" {
			omittedCodeLabel = appendExpandHint(omittedCodeLabel, cmdRoom, allowExpandHint)
		}
		styled := th.Style().Fg(th.Dim).Bg(cmdBg).Italic().Render(omittedCodeLabel)
		blockRows = append(blockRows, blockRow{text: styled, width: ansi.Width(omittedCodeLabel)})
	}
	if !badgePlaced && badgeText != "" {
		bText := ansi.Truncate(badgeText, cmdRoom, "…")
		blockRows = append(blockRows, blockRow{
			text:  th.Style().Fg(badgeClr).Bg(cmdBg).Render(bText),
			width: ansi.Width(bText),
		})
	}

	var rows []string
	dotPrefix := ""
	contPrefix := strings.Repeat(" ", leftMargin)
	if leftMargin > 0 {
		var rawDot string
		if t.status == ToolRunning {
			rawDot = LiveDot(th, t.frame) + " "
		} else {
			rawDot = th.Fg(dotClr, "● ")
		}
		dotPrefix = ansi.Truncate(rawDot, leftMargin, "")
	}
	bgSpace := th.Style().Bg(cmdBg)
	padLeftStr := ""
	if innerPad > 0 {
		padLeftStr = bgSpace.Render(strings.Repeat(" ", innerPad))
	}
	t.headerRows = max(1, len(blockRows))
	for i, br := range blockRows {
		prefix := contPrefix
		if i == 0 {
			prefix = dotPrefix
		}
		content := br.text
		contentW := br.width
		if contentW > cmdRoom {
			content = ansi.Truncate(content, cmdRoom, "")
			contentW = ansi.Width(content)
		}
		trailPad := max(0, blockW-innerPad-contentW)
		row := prefix + padLeftStr + content
		if trailPad > 0 {
			row += bgSpace.Render(strings.Repeat(" ", trailPad))
		}
		rows = append(rows, ansi.Truncate(row, cols, ""))
	}

	var renderedOut []string
	if omittedOutLabel != "" {
		omittedOutLabel = appendExpandHint(omittedOutLabel, outRoom, allowExpandHint)
		renderedOut = append(renderedOut, th.Style().Fg(th.Dim).Italic().Render(omittedOutLabel))
	}
	outClr := th.Muted
	if t.status == ToolError {
		outClr = th.Error
	}
	for _, ol := range outRows {
		renderedOut = append(renderedOut, th.Fg(outClr, ol))
	}

	closed := t.status == ToolDone || t.status == ToolError
	for i, item := range renderedOut {
		marker := "│ "
		if closed && i == len(renderedOut)-1 {
			marker = "└ "
		}
		line := contPrefix + th.Fg(railClr, marker) + item
		rows = append(rows, ansi.Truncate(line, effectiveOutW, ""))
	}
	return rows
}

func (t *ToolCall) toolScriptBadge(th *theme.Theme, rr *toolscript.RunResult, rawContent string) (string, theme.Color) {
	switch t.status {
	case ToolRunning:
		var parts []string
		if !t.startedAt.IsZero() && !t.dockedModal {
			if el := formatElapsedTime(t.startedAt); el != "" {
				parts = append(parts, el)
			}
		}
		if t.progress != nil && t.progress.Counter != "" {
			parts = append(parts, t.progress.Counter)
		}
		return strings.Join(parts, " · "), th.Dim
	case ToolAwaitingApproval:
		return "waiting for approval", th.Warning
	case ToolError:
		if rr != nil && len(rr.Calls) > 0 {
			return "failed · " + formatToolScriptSummary(rr), th.Error
		}
		return "failed", th.Error
	default:
		if rr != nil {
			return formatToolScriptSummary(rr), th.Dim
		}
		if trimmed := strings.TrimSpace(rawContent); trimmed != "" {
			return formatLineCount(trimmed), th.Dim
		}
		return "done", th.Dim
	}
}

func (t *ToolCall) toolScriptOutputRows(rawContent string, outRoom int) (rows []string, omittedLabel string) {
	if t.status == ToolRunning {
		if t.progress != nil && strings.TrimSpace(t.progress.Tail) != "" {
			for line := range strings.SplitSeq(normalizeNewlines(t.progress.Tail), "\n") {
				clean := visibleLine(line)
				if clean != "" {
					rows = append(rows, ansi.Truncate(clean, outRoom, "…"))
				}
			}
		}
		return rows, ""
	}
	if t.status == ToolError {
		if !t.expanded {
			reason := firstFailureLine(rawContent)
			if reason != "" {
				return []string{ansi.Truncate(reason, outRoom, "…")}, ""
			}
			return nil, ""
		}
		for _, line := range normalizeDisplayLines(rawContent) {
			rows = append(rows, ansi.Truncate(visibleLine(line), outRoom, "…"))
		}
		return rows, ""
	}
	trimmed := strings.TrimSpace(rawContent)
	if trimmed == "" || trimmed == "(no output)" {
		return nil, ""
	}
	var all []string
	for _, line := range normalizeDisplayLines(trimmed) {
		clean := visibleLine(line)
		if t.expanded {
			for _, w := range ansi.Wrap(clean, outRoom) {
				all = append(all, w)
			}
		} else {
			all = append(all, ansi.Truncate(clean, outRoom, "…"))
		}
	}
	if !t.expanded && len(all) > maxCollapsedScriptOutput {
		omitted := len(all) - maxCollapsedScriptOutput
		if omitted == 1 {
			omittedLabel = "… +1 output line"
		} else {
			omittedLabel = fmt.Sprintf("… +%d output lines", omitted)
		}
		return all[:maxCollapsedScriptOutput], omittedLabel
	}
	return all, ""
}
