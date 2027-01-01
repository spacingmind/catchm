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
	// dropAnalysis: the sender's version has no analysis.
	dropAnalysis bool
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
		g, both := guest[id]
		if !both {
			planMissing(h, audio, func(s step) { send(true, s) })
			continue
		}
		if h.Busy || g.Busy {
			continue
		}
		switch {
		case h.Sum != g.Sum:
			hostWins, conflict := winner(h, g)
			w, l := g, h
			if hostWins {
				w, l = h, g
			}
			send(hostWins, step{id: id, kind: kindMeeting, size: w.Size, keep: conflict, dropAnalysis: w.Analysis == ""})
			if w.Analysis != "" && w.Analysis != l.Analysis {
				send(hostWins, step{id: id, kind: kindAnalysis, size: w.AnalysisSize})
			}
		case h.Analysis != g.Analysis:
			fromHost := g.Analysis == "" || h.Analysis != "" && newer(h.AnalysisMod, h.Analysis, g.AnalysisMod, g.Analysis)
			size := g.AnalysisSize
			if fromHost {
				size = h.AnalysisSize
			}
			send(fromHost, step{id: id, kind: kindAnalysis, size: size})
		}
		if audio && (h.Audio == "") != (g.Audio == "") {
			send(h.Audio != "", step{id: id, kind: kindAudio, size: h.AudioSize + g.AudioSize})
		}
	}
	for id, g := range guest {
		if _, both := host[id]; !both {
			planMissing(g, audio, func(s step) { send(false, s) })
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

// planMissing handles a meeting only one side has. If both had this very
// version after the last sync, the other side deleted it since: leave
// both as they are.
func planMissing(e entry, audio bool, send func(step)) {
	if e.Busy || e.Base != "" && e.Base == e.Sum {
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
func winner(h, g entry) (hostWins, conflict bool) {
	hSame, gSame := h.Base != "" && h.Base == h.Sum, g.Base != "" && g.Base == g.Sum
	if hSame != gSame {
		return gSame, false
	}
	return newer(h.Mod, h.Sum, g.Mod, g.Sum), true
}

// newer breaks ties by checksum so both computers pick the same one.
func newer(aMod int64, aSum string, bMod int64, bSum string) bool {
	if aMod != bMod {
		return aMod > bMod
	}
	return aSum > bSum
}
