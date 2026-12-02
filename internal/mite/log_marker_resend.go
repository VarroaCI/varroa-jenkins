package mite

import (
	"context"
	"sort"
	"time"
)

// Bounds of the finalized markers that the gateway sends again after the
// final STORED ack.
const (
	// logMarkerResendAge bounds how long the gateway keeps an owed marker.
	// Each idle sweep round (one minute) sends a marker at most once, so a
	// marker gets at most about 30 resends. After that, the recorder's
	// hourly finalizeStaleLogs sweep reads the final index entry and
	// finalizes the run.
	logMarkerResendAge = logTombstoneTTL

	// logMarkersOwedMax bounds the owed markers. The gateway keeps no
	// marker over the bound, and the recorder's sweep finalizes its run
	// from the stored index.
	logMarkersOwedMax = 10000

	// logMarkerResendPassMax bounds the publishes of one resend pass. A
	// full owed set takes logMarkersOwedMax/logMarkerResendPassMax passes
	// (20 minutes), which is less than logMarkerResendAge. If no publish
	// fails, a bus that takes each publish inside logMarkerResendPassTime /
	// logMarkerResendPassMax (60 ms) gets each owed marker before its age
	// bound.
	logMarkerResendPassMax = 500

	// logMarkerResendPassTime bounds the time of one resend pass on
	// h.logClock. The pass starts no publish after it, so a pass ends
	// inside this bound plus one publish wait: the JetStream ack wait of
	// the bus connection, 5 s. The idle sweep round runs after the pass on
	// the same goroutine, so the round keeps the rest of its interval.
	logMarkerResendPassTime = 30 * time.Second

	// logMarkerResendFailuresMax is the number of failed publishes in a
	// row that ends a resend pass. A bus outage fails each publish, and
	// each failure can hold the pass for one publish wait. One failed
	// publish does not end the pass, so a marker whose publish keeps
	// failing does not stop the markers after it.
	logMarkerResendFailuresMax = 3
)

// resendPassEnd names why a resend pass ended. The summary line of the
// pass carries it as "ended".
type resendPassEnd string

const (
	// resendPassEndAll: the pass tried each marker that it took.
	resendPassEndAll resendPassEnd = "all"
	// resendPassEndTime: the pass reached logMarkerResendPassTime.
	resendPassEndTime resendPassEnd = "time"
	// resendPassEndFailures: logMarkerResendFailuresMax publishes in a row
	// failed.
	resendPassEndFailures resendPassEnd = "failures"
	// resendPassEndStopped: the context of the idle sweep ended.
	resendPassEndStopped resendPassEnd = "stopped"
)

// owedFinalizedMarker is a finalized marker that did not reach the bus
// before the final STORED ack, or it carries a gap that the gateway
// marked after the final entry (publishGatewayGap). The final index entry
// is durable, so the marker repeats a fact that the store holds.
type owedFinalizedMarker struct {
	ns, name, jobPath string
	// since is when the marker became owed, on h.logClock.
	since time.Time
	// lastTry is when a publish of the marker was last tried, on
	// h.logClock. oweFinalizedMarker sets it to since, because the drain
	// tried the marker until then. A pass tries the markers with the
	// oldest value first, so a marker owed later never goes ahead of a
	// marker that a pass tried before it.
	lastTry time.Time
	// gap is true when the marker also carries the gateway-gap mark
	// (finalizedMarker).
	gap bool
}

// owedResend is one owed marker that a resend pass sends.
type owedResend struct {
	runID string
	m     owedFinalizedMarker
}

// logStopping reports whether Close ran.
func (h *BusHandler) logStopping() bool {
	select {
	case <-h.logStop:
		return true
	default:
		return false
	}
}

// oweFinalizedMarker records that the finalized marker of runID did not
// reach the bus before the final STORED ack. A gateway restart loses the
// record. The mite already released the final chunk, so the recorder's
// finalizeStaleLogs sweep then finalizes the run from the stored final
// index entry. gap is the run's gateway-gap mark. A known marker keeps
// a gap that it already holds. A gap owed after the final entry is lost
// on a gateway restart too, and the recorder's sweep does not restore it:
// the summary is finalized, and no index entry stores the gap.
func (h *BusHandler) oweFinalizedMarker(ns, name, runID, jobPath string, gap bool) {
	now := h.logClock()
	h.logMarkerMu.Lock()
	if h.logMarkersOwed == nil {
		h.logMarkersOwed = make(map[string]*owedFinalizedMarker)
	}
	m, known := h.logMarkersOwed[runID]
	if known && gap {
		m.gap = true
	}
	full := !known && len(h.logMarkersOwed) >= logMarkersOwedMax
	if !known && !full {
		h.logMarkersOwed[runID] = &owedFinalizedMarker{ns: ns, name: name, jobPath: jobPath, since: now, lastTry: now, gap: gap}
	}
	h.logMarkerMu.Unlock()
	if full {
		h.log().Warn("too many owed finalized markers, this marker is not sent again",
			"run_id", runID, "controller", ns+"/"+name, "max", logMarkersOwedMax)
		return
	}
	h.log().Warn("a finalized marker did not reach the bus, the idle sweep sends it again",
		"run_id", runID, "controller", ns+"/"+name, "gap", gap)
}

// resendOwedMarkers runs one resend pass. It drops each owed marker
// older than logMarkerResendAge with no publish. It then sends at most
// logMarkerResendPassMax owed markers again, the marker tried longest ago
// first, and keeps the others for the next pass. A failed publish keeps
// its marker, and the pass goes on to the next marker.
// logMarkerResendFailuresMax failures in a row end the pass: the bus is
// most likely down, and each failure can hold the pass for one publish
// wait. The pass starts no publish after logMarkerResendPassTime.
//
// The pass stamps lastTry with its start time before each publish, so
// each marker that it tried goes behind each marker that it did not
// reach. A tried marker is tried again only after each marker that was
// owed at the start of its pass is tried or dropped. A marker that
// always fails therefore costs one publish wait in each turn of the owed
// set, and only failures in a row end a pass. The pass holds no lock
// while it publishes. It writes one summary line, and no line for each
// marker that it sends or drops. A marker that gains its gap while its
// publish runs stays owed, and the next pass sends it with the gap.
func (h *BusHandler) resendOwedMarkers(ctx context.Context) {
	now := h.logClock()
	items, dropped := h.owedMarkersForPass(now)
	sent, failed, inARow := 0, 0, 0
	ended := resendPassEndAll
	for _, it := range items {
		if ctx.Err() != nil {
			ended = resendPassEndStopped
			break
		}
		if h.logClock().Sub(now) >= logMarkerResendPassTime {
			ended = resendPassEndTime
			break
		}
		h.logMarkerMu.Lock()
		if m, ok := h.logMarkersOwed[it.runID]; ok {
			m.lastTry = now
		}
		h.logMarkerMu.Unlock()
		if !h.publishRunLogBestEffort(it.m.ns, it.m.name, it.runID, it.m.jobPath, finalizedMarker(it.m.gap)) {
			failed++
			if inARow++; inARow >= logMarkerResendFailuresMax {
				ended = resendPassEndFailures
				break
			}
			continue
		}
		inARow = 0
		h.logMarkerMu.Lock()
		if m, ok := h.logMarkersOwed[it.runID]; ok && m.gap && !it.m.gap {
			// The marker gained its gap while the publish ran. The
			// publish carried no gap, so the marker stays owed.
			h.logMarkerMu.Unlock()
			sent++
			continue
		}
		delete(h.logMarkersOwed, it.runID)
		h.logMarkerMu.Unlock()
		sent++
	}
	h.logResendPass(sent, failed, dropped, ended)
}

// owedMarkersForPass deletes each owed marker older than
// logMarkerResendAge and returns how many it deleted. It returns at most
// logMarkerResendPassMax of the other markers, the marker tried longest
// ago first.
func (h *BusHandler) owedMarkersForPass(now time.Time) ([]owedResend, int) {
	var items []owedResend
	dropped := 0
	h.logMarkerMu.Lock()
	for runID, m := range h.logMarkersOwed {
		if now.Sub(m.since) >= logMarkerResendAge {
			delete(h.logMarkersOwed, runID)
			dropped++
			continue
		}
		items = append(items, owedResend{runID: runID, m: *m})
	}
	h.logMarkerMu.Unlock()

	sort.Slice(items, func(i, j int) bool {
		if !items[i].m.lastTry.Equal(items[j].m.lastTry) {
			return items[i].m.lastTry.Before(items[j].m.lastTry)
		}
		return items[i].runID < items[j].runID
	})
	if len(items) > logMarkerResendPassMax {
		items = items[:logMarkerResendPassMax]
	}
	return items, dropped
}

// logResendPass writes the summary line of one resend pass, with the
// owed markers left after it and the cause of its end. A pass that
// dropped no marker and tried none writes no line. A failed publish, a
// dropped marker, or the end at the time bound makes the line a warning:
// the recorder's sweep finalizes each dropped run from the stored index,
// and a pass that ends at the time bound leaves markers that a healthy
// bus takes in one pass.
func (h *BusHandler) logResendPass(sent, failed, dropped int, ended resendPassEnd) {
	if sent+failed+dropped == 0 {
		return
	}
	h.logMarkerMu.Lock()
	owed := len(h.logMarkersOwed)
	h.logMarkerMu.Unlock()
	write := h.log().Info
	if failed > 0 || dropped > 0 || ended == resendPassEndTime {
		write = h.log().Warn
	}
	write("a resend pass of the owed finalized markers ended",
		"sent", sent, "failed", failed, "dropped_by_age", dropped, "owed", owed, "max", logMarkerResendPassMax,
		"ended", string(ended))
}
