package routes

import (
	"fmt"
	"strings"

	syncmgr "go.keploy.io/server/v3/pkg/agent/proxy/syncMock"
	"go.uber.org/zap"
)

// retiredLeftOutNamesMax bounds the test case names included in the
// retired-recorder summary WARN (retiredLeftOut.say).
const retiredLeftOutNamesMax = 20

// retiredLeftOut tracks test cases left out because one or more connection
// recorders retired (excluding test cases already accounted for by
// stopCutLeftOut). Each suppressed test case is counted once even if it
// overlapped multiple retired connections.
type retiredLeftOut struct {
	names   []string
	total   int
	sources []syncmgr.OrphanSource
	seen    map[syncmgr.OrphanSource]struct{}
}

// add records one suppressed test case attributed to sources. Each call counts
// the test case once in total.
func (l *retiredLeftOut) add(name string, sources []syncmgr.OrphanSource) {
	if len(sources) == 0 {
		return
	}
	l.total++
	if len(l.names) < retiredLeftOutNamesMax {
		l.names = append(l.names, name)
	}
	if l.seen == nil {
		l.seen = make(map[syncmgr.OrphanSource]struct{})
	}
	for _, src := range sources {
		if _, ok := l.seen[src]; ok {
			continue
		}
		l.seen[src] = struct{}{}
		l.sources = append(l.sources, src)
	}
}

func (l *retiredLeftOut) listed() []string {
	if l.total <= len(l.names) {
		return l.names
	}
	return append(append([]string(nil), l.names...), fmt.Sprintf("and %d more", l.total-len(l.names)))
}

func retiredTestVerb(n int) string {
	if n == 1 {
		return "test was"
	}
	return "tests were"
}

func formatRetiredSource(src syncmgr.OrphanSource) (proto, dest, reason string) {
	proto = src.Protocol
	if proto == "" {
		proto = "unknown"
	}
	dest = src.Dest
	if dest == "" {
		dest = "unknown destination"
	}
	reason = src.Reason
	if reason == "" {
		reason = "recorder retired"
	}
	return proto, dest, reason
}

// say emits one plain-English WARN at recording end when any test case was
// left out because a connection's recorder retired.
func (l *retiredLeftOut) say(logger *zap.Logger) {
	if l.total == 0 || len(l.sources) == 0 {
		return
	}
	if len(l.sources) == 1 {
		proto, dest, reason := formatRetiredSource(l.sources[0])
		msg := fmt.Sprintf("agent: %d %s left out because the %s recorder for %s retired (%s)",
			l.total, retiredTestVerb(l.total), proto, dest, reason)
		logger.Warn(msg,
			zap.Int("test_cases_left_out", l.total),
			zap.Strings("test_cases", l.listed()),
			zap.String("protocol", proto),
			zap.String("destination", dest),
			zap.String("reason", reason),
		)
		return
	}
	descs := make([]string, 0, len(l.sources))
	for _, src := range l.sources {
		proto, dest, reason := formatRetiredSource(src)
		descs = append(descs, fmt.Sprintf("%s recorder for %s (%s)", proto, dest, reason))
	}
	msg := fmt.Sprintf("agent: %d %s left out because recorders retired: %s",
		l.total, retiredTestVerb(l.total), strings.Join(descs, "; "))
	logger.Warn(msg,
		zap.Int("test_cases_left_out", l.total),
		zap.Strings("test_cases", l.listed()),
		zap.Strings("recorders", descs),
	)
}
