package main

import (
	"fmt"
	"io"
	"strconv"
	"strings"

	"standeside-alert/internal/postproc"
)

// preview prints what a people channel would do with one alert. It sends nothing
// and opens no channel, state file or alerts file.
//
// arg is the alert line. When it is empty, one alert is read from in and a
// single trailing newline is removed. The message is peopleMessage(mark(input)),
// the same path delivery uses. Config errors (rules, templates, ALERT_TZ) are
// written to errw and return 1, with nothing written to out.
func preview(arg string, in io.Reader, out, errw io.Writer) int {
	if arg == "" {
		b, err := io.ReadAll(in)
		if err != nil {
			fmt.Fprintf(errw, "alert-dispatch: %v\n", err)
			return 1
		}
		arg = strings.TrimSuffix(string(b), "\n")
		arg = strings.TrimSuffix(arg, "\r")
	}
	if err := loadTimezone(); err != nil {
		fmt.Fprintf(errw, "alert-dispatch: %v\n", err)
		return 1
	}
	if err := loadRules(); err != nil {
		fmt.Fprintf(errw, "alert-dispatch: %v\n", err)
		return 1
	}
	writePreview(out, previewOf(arg, rules, cfg.maxMsgBytes))
	return 0
}

// previewResult is what one alert previews as: the rule, what happens to it, and
// the message a people channel would get. A filtered alert has no message.
type previewResult struct {
	rule    int // 1-based; 0 means none
	when    string
	action  string
	reason  string
	message string
	hasMsg  bool
	to      []int // channel instance ids the rule sends to; nil = every channel
}

// previewOf computes one alert's preview from rs, truncated to maxBytes. It is
// what --preview prints and what the web preview returns. It reads nothing
// shared, so the web server can call it for several requests at once.
func previewOf(arg string, rs *postproc.Rules, maxBytes int) previewResult {
	line := mark(arg)
	text, filtered, res := previewMessage(line, rs, maxBytes)
	reason := res.Reason
	// previewMessage stays silent on these two; the preview is what says why.
	// Putting the text there would make delivery log a line it does not log today.
	if rs == nil {
		reason = "ALERT_RULES is not set"
	} else if isSelfAlert(line) {
		reason = "dispatch_failing self-alert is not post-processed"
	}
	p := previewResult{action: "raw", reason: reason}
	if res.Rule >= 0 {
		if when, ok := rs.When(res.Rule); ok {
			p.rule, p.when = res.Rule+1, when
		}
	}
	p.to = res.To
	switch {
	case filtered:
		p.action = "filter"
	case res.Action == postproc.Render:
		p.action = "render"
	}
	if !filtered {
		p.message, p.hasMsg = text, true
	}
	return p
}

// writePreview prints a preview the way --preview always has.
func writePreview(out io.Writer, p previewResult) {
	if p.rule == 0 {
		fmt.Fprintf(out, "rule: none\n")
	} else {
		fmt.Fprintf(out, "rule: %d  when: %s\n", p.rule, p.when)
	}
	fmt.Fprintf(out, "action: %s\n", p.action)
	if len(p.to) > 0 {
		ids := make([]string, len(p.to))
		for i, id := range p.to {
			ids[i] = strconv.Itoa(id)
		}
		fmt.Fprintf(out, "to: %s\n", strings.Join(ids, ","))
	}
	if p.action == "raw" && p.reason != "" {
		fmt.Fprintf(out, "reason: %s\n", p.reason)
	}
	if p.hasMsg {
		fmt.Fprintf(out, "---\n%s\n", p.message)
	}
}
