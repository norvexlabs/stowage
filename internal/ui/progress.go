package ui

import (
	"fmt"
	"slices"
	"time"

	"charm.land/bubbles/v2/progress"
	"github.com/charmbracelet/x/ansi"
)

// transfers are the byte transfers a run log shows on its bar, by label, in the order they began.
type transfers struct {
	order []string
	of    map[string][2]int64 // done, total
}

// redrawEvery bounds how often a transfer's progress redraws the bar.
const redrawEvery = 100 * time.Millisecond

// barWidth is the bar's width in cells, and maxLabel the label's at most: with the bytes beside
// them, the line fits 80 columns.
const (
	barWidth = 24
	maxLabel = 20
)

// Progress shows the transfer label at done of total bytes on the run log's last line: bubbles'
// progress bar, the label and the bytes; several transfers at once share the line, their bytes
// summed. It reports whether it shows it: plain, or with total unknown (0 or less), it shows
// nothing, and the caller logs its progress as it would without it.
func (l *RunLog) Progress(label string, done, total int64) bool {
	if !l.on || total <= 0 {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.bar.of == nil {
		l.bar.of = map[string][2]int64{}
	}
	if _, ok := l.bar.of[label]; !ok {
		l.bar.order = append(l.bar.order, label)
	}
	l.bar.of[label] = [2]int64{min(max(done, 0), total), total}
	l.draw(false)
	return true
}

// ProgressDone ends the transfer label: the bar shows the others, or is erased when none is left.
func (l *RunLog) ProgressDone(label string) {
	if !l.on {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.bar.of[label]; !ok {
		return
	}
	delete(l.bar.of, label)
	l.bar.order = slices.DeleteFunc(l.bar.order, func(s string) bool { return s == label })
	l.erase()
	l.draw(true)
}

// draw draws the bar on the last line, now when force, else at most every redrawEvery. Called with
// mu held.
func (l *RunLog) draw(force bool) {
	if len(l.bar.order) == 0 {
		return
	}
	now := l.now()
	if !force && l.drawn && now.Sub(l.drewAt) < redrawEvery {
		return
	}
	var done, total int64
	for _, s := range l.bar.order {
		d := l.bar.of[s]
		done, total = done+d[0], total+d[1]
	}
	label := l.bar.order[0]
	if n := len(l.bar.order); n > 1 {
		label = fmt.Sprintf("%d transfers", n)
	}
	// One terminal line: a line that wraps is not erased whole.
	label = ansi.Truncate(label, maxLabel, "…")
	bar := progress.New(progress.WithWidth(barWidth), progress.WithoutPercentage(), progress.WithDefaultBlend())
	frac := float64(done) / float64(total)
	fmt.Fprintf(l.out(), "%s%s %s %s", eraseLine, dim.Render(label), bar.ViewAs(frac),
		dim.Render(fmt.Sprintf("%s of %s (%d %%)", ByteSize(done), ByteSize(total), done*100/total)))
	l.drawn, l.drewAt = true, now
}

// erase erases the bar's line when it is drawn. Called with mu held.
func (l *RunLog) erase() {
	if l.drawn {
		fmt.Fprint(l.out(), eraseLine)
		l.drawn = false
	}
}

// ByteSize is n bytes for people: B, KiB, MiB or GiB, one decimal past bytes.
func ByteSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	v, i := float64(n)/unit, 0
	for v >= unit-0.05 && i < 2 { // 1023.96 KiB is said 1.0 MiB, not 1024.0 KiB
		v /= unit
		i++
	}
	return fmt.Sprintf("%.1f %s", v, []string{"KiB", "MiB", "GiB"}[i])
}
