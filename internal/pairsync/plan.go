package pairsync

import (
	"slices"
	"strings"
)

type kind string

const (
	kindMeeting  kind = "meeting"
	kindAnalysis kind = "analysis"
	kindAudio    kind = "audio"
)

// step is one thing one computer sends the other.
type step struct {
	id   string
	kind kind
	size int64
	// keep: the receiver's version has edits of its own; keep a copy.
	keep bool
	// drop: the winning version has no analysis; remove the receiver's.
	drop bool
}

// plan decides who sends what. Both computers run it on the same two
// lists, so they agree without discussing it.
func plan(host, guest map[string]entry, audio bool) (hostSends, guestSends []step) {
	send := func(fromHost bool, s step) {
		if fromHost {
			hostSends = append(hostSends, s)
		} else {
			guestSends = append(guestSends, s)
		}
	}
	for id, h := range host {
		g, known := guest[id]
		if h.Gone {
			if known && !g.Gone {
				planMissing(g, h, audio, func(s step) { send(false, s) })
			}
			continue
		}
		if !known || g.Gone {
			planMissing(h, g, audio, func(s step) { send(true, s) })
			continue
		}
		if h.Busy || g.Busy {
			continue
		}
		hostWins, conflict := false, false
		if h.Sum != g.Sum {
			hostWins, conflict = winner(h, g)
			size := g.Size
			if hostWins {
				size = h.Size
			}
			send(hostWins, step{id: id, kind: kindMeeting, size: size, keep: conflict})
		}
		if h.Analysis != g.Analysis {
			fromHost, s := planAnalysis(h, g, hostWins, conflict)
			send(fromHost, s)
		}
		if audio && (h.Audio == "") != (g.Audio == "") {
			send(h.Audio != "", step{id: id, kind: kindAudio, size: h.AudioSize + g.AudioSize})
		}
	}
	for id, g := range guest {
		if _, known := host[id]; !known && !g.Gone {
			planMissing(g, entry{}, audio, func(s step) { send(false, s) })
		}
	}
	for _, s := range [][]step{hostSends, guestSends} {
		slices.SortFunc(s, func(a, b step) int {
			if a.kind != b.kind {
				return kindOrder(a.kind) - kindOrder(b.kind)
			}
			return strings.Compare(a.id, b.id)
		})
	}
	return hostSends, guestSends
}

// Text first: it's small and most useful if the connection drops while
// recordings are still copying.
func kindOrder(k kind) int { return slices.Index([]kind{kindMeeting, kindAnalysis, kindAudio}, k) }

// planMissing handles a meeting only one side has; other is what the
// other side remembers of it. If that's this very version, it deleted the
// meeting since: leave both as they are.
func planMissing(e, other entry, audio bool, send func(step)) {
	if e.Busy || other.Gone && other.Base == e.Sum {
		return
	}
	send(step{id: e.ID, kind: kindMeeting, size: e.Size})
	if e.Analysis != "" {
		send(step{id: e.ID, kind: kindAnalysis, size: e.AnalysisSize})
	}
	if audio && e.Audio != "" {
		send(step{id: e.ID, kind: kindAudio, size: e.AudioSize})
	}
}

// winner picks the version both keep when a meeting differs: the side
// that changed since the last sync or, if both did, the newer edit.
//
// A side is ahead only when the version it started from is what the other
// side has now. Its own history alone doesn't prove that: a copied or
// restored CatchM folder has a history that isn't its own.
func winner(h, g entry) (hostWins, conflict bool) {
	hostAhead, guestAhead := h.Base != "" && h.Base == g.Sum, g.Base != "" && g.Base == h.Sum
	if hostAhead != guestAhead {
		return hostAhead, false
	}
	return newer(h.Mod, h.Sum, g.Mod, g.Sum), true
}

// planAnalysis decides about two different analyses of one meeting. It's
// judged on its own, because finding flows changes only the analysis. But
// it's made from the summary in meeting.md, so when nobody is clearly
// ahead it goes with the version of the meeting that won.
func planAnalysis(h, g entry, hostWins, conflict bool) (fromHost bool, s step) {
	s = step{id: h.ID, kind: kindAnalysis}
	hostAhead, guestAhead := h.AnalysisBase == g.Analysis, g.AnalysisBase == h.Analysis
	differs := h.Sum != g.Sum
	switch {
	case !conflict && hostAhead != guestAhead:
		fromHost = hostAhead
	case differs:
		fromHost, s.keep = hostWins, true
	default:
		fromHost, s.keep = newer(h.AnalysisMod, h.Analysis, g.AnalysisMod, g.Analysis), true
	}
	w := g
	if fromHost {
		w = h
	}
	if w.Analysis != "" {
		s.size = w.AnalysisSize
		return fromHost, s
	}
	if differs && fromHost == hostWins {
		s.drop = true
		return fromHost, s
	}
	// Same meeting, and only one side has an analysis: both get it.
	return !fromHost, step{id: h.ID, kind: kindAnalysis, size: h.AnalysisSize + g.AnalysisSize}
}

// newer breaks ties by checksum so both computers pick the same one.
func newer(aMod int64, aSum string, bMod int64, bSum string) bool {
	if aMod != bMod {
		return aMod > bMod
	}
	return aSum > bSum
}
