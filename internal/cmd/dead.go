package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/hemm-ems/hactl/internal/config"
	"github.com/hemm-ems/hactl/internal/degeneracy"
	"github.com/hemm-ems/hactl/internal/haapi"
)

// `--dead <dur>` answers "which entities had no valid state for <dur>" from
// what hactl already holds, and asks the recorder only about the rest, in
// small sequential requests sent once (#198, D-238; #218, D-270). It never
// asks an open-ended question: #195 and #218 showed what one costs on a real
// house.

// deadWindowCap is the longest window --dead accepts. Past it a flapping
// entity's history is unbounded in rows, and HA's default recorder keeps 10
// days anyway, so a longer window could only answer `partly_recorded` for the
// entities the recorder is asked about.
const deadWindowCap = 30 * 24 * time.Hour

// deadHistoryBatchBytes bounds one history request's filter_entity_id list.
// HA 2026.11 accepted a 16 KB query in TestOracleDeadHistoryShape; 4 KB keeps
// each recorder query to about a hundred ids, also over a short window where
// deadBatchEntityDays alone would allow more.
const deadHistoryBatchBytes = 4096

// Verdict reasons. The first three are decided (dead); the last two are not,
// and are listed so that "not dead" is never inferred from a missing answer.
const (
	deadGhost       = "ghost"           // restored: no live entity behind the state
	deadUnchanged   = "unchanged"       // invalid, and unchanged since before the window
	deadNoValid     = "no_valid_state"  // the recorder covers the window; every row invalid
	deadUnrecorded  = "unrecorded"      // the recorder has no rows (excluded, purged, never recorded)
	deadPartlyKnown = "partly_recorded" // rows start after the window opens; what came before is unknown
)

// timestampStateDomains are the domains whose state is the time the entity
// was last used, `unknown` until it first is: a never-pressed button is
// healthy, not dead. Read from HA 2026.11.2's entity base classes (each
// `state` returns a `__last_*` timestamp or None); input_button inherits
// ButtonEntity.
var timestampStateDomains = map[string]bool{
	"ai_task": true, "button": true, "conversation": true, "event": true,
	"image": true, "infrared": true, "input_button": true, "notify": true,
	"radio_frequency": true, "scene": true, "stt": true, "tts": true,
	"wake_word": true,
}

// validState reports whether state is a valid state for entityID: anything
// but unavailable, and anything but unknown outside the timestamp domains.
func validState(entityID, state string) bool {
	switch state {
	case "unavailable":
		return false
	case "unknown":
		return timestampStateDomains[haapi.EntityIDDomain(entityID)]
	}
	return true
}

// deadVerdict is one entity's answer under --dead. dead is false for an
// undecided entity; alive entities get no verdict at all.
type deadVerdict struct {
	reason string
	dead   bool
}

// deadFromWhatWeHold decides every entity it can without the recorder and
// returns the ids it cannot, in input order.
//
// A valid current state is alive for any window. A restored state is a ghost
// (#54). An invalid state whose last_changed is older than the window start
// has been that state, continuously, since then: last_changed resets on every
// restart (HA core.py), so an OLD last_changed is conclusive.
func deadFromWhatWeHold(states []entityState, windowStart time.Time) (map[string]deadVerdict, []string) {
	verdicts := map[string]deadVerdict{}
	var ask []string
	for _, s := range states {
		switch {
		case isRestoredAttr(s.Attributes):
			verdicts[s.EntityID] = deadVerdict{reason: deadGhost, dead: true}
		case validState(s.EntityID, s.State):
			// alive
		default:
			changed, err := time.Parse(time.RFC3339Nano, s.LastChanged)
			if err == nil && !changed.After(windowStart) {
				verdicts[s.EntityID] = deadVerdict{reason: deadUnchanged, dead: true}
				continue
			}
			ask = append(ask, s.EntityID)
		}
	}
	return verdicts, ask
}

// historyBatches splits ids into lists whose comma-joined length stays
// within deadHistoryBatchBytes and whose length stays within maxIDs. An id
// longer than the budget gets a batch of its own rather than being dropped.
func historyBatches(ids []string, maxIDs int) [][]string {
	var out [][]string
	cur := make([]string, 0, min(len(ids), maxIDs))
	size := 0
	for _, id := range ids {
		add := len(id)
		if len(cur) > 0 {
			add++ // the comma
		}
		if len(cur) > 0 && (size+add > deadHistoryBatchBytes || len(cur) >= maxIDs) {
			out = append(out, cur)
			cur, size = make([]string, 0, min(len(ids), maxIDs)), 0
			add = len(id)
		}
		cur = append(cur, id)
		size += add
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}

// deadBatchEntityDays bounds one history request by what it costs Home
// Assistant, which runs a request to completion whether or not hactl still
// waits for it (#218, D-270): entities × days of window. 50 is 50 entities over
// one day, or more over a shorter window. The cost of one such request on a
// real house was not measured; it is 1/30 of the request that timed out there.
const deadBatchEntityDays = 50

// deadHeavyRequests is the most history requests a capped --dead plans
// before it asks for --allow-heavy (D-271).
const deadHeavyRequests = 100

// deadOpts is how a caller asks judgeDead: the window, how the caller spelled
// it (for the refusal), and whether D-271's cap applies.
type deadOpts struct {
	window  time.Duration
	spelled string
	capped  bool
}

// deadAsk is one entity the recorder is asked about: only the part of the
// window before its last change, since the state after it is the current one.
type deadAsk struct {
	id      string
	changed time.Time
}

// deadRequest is one planned history request.
type deadRequest struct {
	w   timeWindow
	ids []string
}

// deadWindowsFor returns the D-232 windows of (windowStart, now), and for
// each one the asked entities whose last change lies after the window's start.
func deadWindowsFor(windowStart, now time.Time, ask []deadAsk) ([]timeWindow, [][]string) {
	windows := logbookWindows(windowStart, now)
	members := make([][]string, len(windows))
	for i, w := range windows {
		for _, a := range ask {
			if w.start.Before(a.changed) {
				members[i] = append(members[i], a.id)
			}
		}
	}
	return windows, members
}

// deadBatches cuts one window's ids into requests of at most
// deadBatchEntityDays entity-days and deadHistoryBatchBytes of ids.
func deadBatches(w timeWindow, ids []string) []deadRequest {
	// A later window starts 1 µs early (D-232's overlap); that is no day.
	span := w.end.Sub(w.start).Truncate(time.Second)
	perBatch := math.MaxInt // under a second: the byte budget alone binds
	if span > 0 {
		perBatch = max(1, int(float64(deadBatchEntityDays)/(span.Hours()/24)))
	}
	batches := historyBatches(ids, perBatch)
	out := make([]deadRequest, 0, len(batches))
	for _, b := range batches {
		out = append(out, deadRequest{w: w, ids: b})
	}
	return out
}

// deadPlanBound counts the requests the window takes if no entity is found
// alive on the way, and the entity-days asked about: the most it can cost.
func deadPlanBound(windows []timeWindow, members [][]string, ask []deadAsk, windowStart time.Time) (requests int, entityDays float64) {
	for i, w := range windows {
		requests += len(deadBatches(w, members[i]))
	}
	for _, a := range ask {
		entityDays += a.changed.Sub(windowStart).Hours() / 24
	}
	return requests, entityDays
}

// checkDeadPlan is D-271: a capped --dead above logbookWindowCap, or one that
// can take more than deadHeavyRequests requests, is refused before any is sent.
func checkDeadPlan(opts deadOpts, entities, requests int, entityDays float64) error {
	if !opts.capped || flagAllowHeavy || (opts.window <= logbookWindowCap && requests <= deadHeavyRequests) {
		return nil
	}
	return fmt.Errorf("--dead %s would ask the recorder about %d entities (%.0f entity-days) in up to %d requests; "+
		"above 7d or above %d requests it is heavy for Home Assistant, which runs every request to completion even "+
		"after hactl stops waiting (#218).\nNarrow the listing (--pattern, --domain, --area, …) or the window, or pass "+
		"--allow-heavy to read it anyway", opts.spelled, entities, entityDays, requests, deadHeavyRequests)
}

// deadHistory is the recorder half of --dead: one request at a time, each
// sent once, stopping at the first failure — a partial answer would leave
// some entities silently undecided, and a retry would make Home Assistant run
// the same heavy query again (#218).
type deadHistory interface {
	GetHistoryMinimal(ctx context.Context, start, end string, entityIDs []string) (map[string][]haapi.MinimalHistoryRow, error)
}

// deadRows is what the recorder said about one entity over the windows asked.
type deadRows struct {
	alive   bool
	anyRows bool
	oldest  []haapi.MinimalHistoryRow // the rows of the window that starts at windowStart
}

// deadAsks pairs each id the states cannot decide with its last change; an
// unreadable one asks about the whole window.
func deadAsks(states []entityState, askIDs []string, now time.Time) []deadAsk {
	changedAt := map[string]time.Time{}
	for _, s := range states {
		if t, err := time.Parse(time.RFC3339Nano, s.LastChanged); err == nil && t.Before(now) {
			changedAt[s.EntityID] = t
		}
	}
	ask := make([]deadAsk, 0, len(askIDs))
	for _, id := range askIDs {
		c, ok := changedAt[id]
		if !ok {
			c = now
		}
		ask = append(ask, deadAsk{id: id, changed: c})
	}
	return ask
}

// judgeDead returns the verdict of every entity that is dead or undecided
// over the window ending at now. Alive entities are absent (D-238, D-270).
func judgeDead(ctx context.Context, client deadHistory, states []entityState, now time.Time, opts deadOpts) (map[string]deadVerdict, error) {
	windowStart := now.Add(-opts.window)
	verdicts, askIDs := deadFromWhatWeHold(states, windowStart)
	if len(askIDs) == 0 {
		return verdicts, nil
	}
	ask := deadAsks(states, askIDs, now)
	windows, members := deadWindowsFor(windowStart, now, ask)
	bound, entityDays := deadPlanBound(windows, members, ask, windowStart)
	if err := checkDeadPlan(opts, len(ask), bound, entityDays); err != nil {
		return nil, err
	}
	rows := map[string]*deadRows{}
	for _, id := range askIDs {
		rows[id] = &deadRows{}
	}
	if err := askDeadHistory(ctx, client, windows, members, bound, rows); err != nil {
		return nil, err
	}
	for _, id := range askIDs {
		if v, alive := judgeDeadRows(rows[id], windowStart); !alive {
			verdicts[id] = v
		}
	}
	return verdicts, nil
}

// askDeadHistory sends the planned requests, newest window first so a live
// entity is found soonest and not asked about again, one at a time, each
// once; the first failure ends it (D-270).
func askDeadHistory(ctx context.Context, client deadHistory, windows []timeWindow, members [][]string, bound int, rows map[string]*deadRows) error {
	sent := 0
	for i := len(windows) - 1; i >= 0; i-- {
		var still []string
		for _, id := range members[i] {
			if !rows[id].alive {
				still = append(still, id)
			}
		}
		w := windows[i]
		for _, req := range deadBatches(w, still) {
			sent++
			answer, err := client.GetHistoryMinimal(ctx, w.start.UTC().Format(time.RFC3339Nano), w.end.UTC().Format(time.RFC3339Nano), req.ids)
			if err != nil {
				return fmt.Errorf("--dead: recorder history, batch %d of at most %d (%s – %s, %d entities): %w\n"+
					"Nothing more was sent and nothing was retried; Home Assistant may still be finishing this request (#218)",
					sent, bound, w.start.UTC().Format(time.RFC3339), w.end.UTC().Format(time.RFC3339), len(req.ids), err)
			}
			for _, id := range req.ids {
				rows[id].add(id, answer[id], i == 0)
			}
		}
	}
	return nil
}

// add takes one window's rows for entityID (minimal_response rows after the
// first carry no entity_id).
func (r *deadRows) add(entityID string, got []haapi.MinimalHistoryRow, oldest bool) {
	if len(got) > 0 {
		r.anyRows = true
	}
	if oldest {
		r.oldest = got
	}
	for _, row := range got {
		if validState(entityID, row.State) {
			r.alive = true
			return
		}
	}
}

// judgeDeadRows decides one entity from what the recorder said over the
// windows asked. HA stamps a window's start-time state with the window start
// itself (TestOracleDeadHistoryShape), so an oldest window without rows, or
// whose first row is later than that, means the recorder does not reach back
// to the window start.
func judgeDeadRows(r *deadRows, windowStart time.Time) (deadVerdict, bool) {
	switch {
	case r.alive:
		return deadVerdict{}, true
	case !r.anyRows:
		return deadVerdict{reason: deadUnrecorded}, false
	case len(r.oldest) == 0:
		return deadVerdict{reason: deadPartlyKnown}, false
	}
	first, err := time.Parse(time.RFC3339Nano, r.oldest[0].LastChanged)
	if err != nil || first.After(windowStart.Add(time.Millisecond)) {
		return deadVerdict{reason: deadPartlyKnown}, false
	}
	return deadVerdict{reason: deadNoValid, dead: true}, false
}

// parseDeadWindow reads the --dead value: a window like --since's, capped.
func parseDeadWindow(raw string) (time.Duration, error) {
	d, err := parseDuration(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("--dead %q: %w", raw, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("--dead %q: the window must be positive", raw)
	}
	if d > deadWindowCap {
		return 0, fmt.Errorf("--dead %q: longer than %s, which is the most --dead asks the recorder about", raw, "30d")
	}
	return d, nil
}

// Device verdict reasons (D-238).
const (
	deadAllEntities   = "all_entities_dead"  // every enabled entity with a state is dead
	deadNoStateful    = "no_stateful_entity" // nothing to judge it by: disabled or stateless entities only
	deadPartlyDecided = "entities_undecided" // none alive, some undecided
)

// judgeDevice derives a device's verdict from its entities' (D-238): alive
// when any enabled entity with a state is alive; dead when every one is
// dead; undecided otherwise. hasState says whether an entity has a state at
// all (a disabled entity has none and says nothing about the device).
func judgeDevice(entities []haapi.EntityRegistryEntry, hasState map[string]bool, verdicts map[string]deadVerdict) (deadVerdict, bool) {
	judged, dead := 0, 0
	for _, e := range entities {
		if e.DisabledBy != "" || !hasState[e.EntityID] {
			continue
		}
		judged++
		v, decided := verdicts[e.EntityID]
		if !decided {
			return deadVerdict{}, true // no verdict means alive
		}
		if v.dead {
			dead++
		}
	}
	switch {
	case judged == 0:
		return deadVerdict{reason: deadNoStateful}, false
	case dead == judged:
		return deadVerdict{reason: deadAllEntities, dead: true}, false
	default:
		return deadVerdict{reason: deadPartlyDecided}, false
	}
}

// filterEntitiesByDead keeps the entities that are dead or undecided over
// the ent ls --dead window, in order, and returns their verdicts.
func filterEntitiesByDead(ctx context.Context, client deadHistory, states []entityState) ([]entityState, map[string]deadVerdict, error) {
	verdicts, err := judgeDead(ctx, client, states, time.Now(), deadOpts{window: flagEntDead.d, spelled: flagEntDead.raw, capped: true})
	if err != nil {
		return nil, nil, err
	}
	kept := states[:0]
	for _, s := range states {
		if _, ok := verdicts[s.EntityID]; ok {
			kept = append(kept, s)
		}
	}
	return kept, verdicts, nil
}

// filterDevicesByDead keeps the devices that are dead or undecided over the
// --dead window and returns their verdicts. It reads the states once and asks
// the recorder only about the listed devices' entities (D-238).
func filterDevicesByDead(ctx context.Context, cfg *config.Config, rc *registryContext, devices []haapi.DeviceRegistryEntry) ([]haapi.DeviceRegistryEntry, map[string]deadVerdict, error) {
	client := sessionOf(ctx).restFor(cfg)
	byID, err := statesByEntityID(ctx, client, "--dead")
	if err != nil {
		return nil, nil, err
	}
	hasState := map[string]bool{}
	var judged []entityState
	for _, d := range devices {
		for _, e := range rc.EntitiesOfDevice(d.ID) {
			if s, ok := byID[e.EntityID]; ok && e.DisabledBy == "" {
				hasState[e.EntityID] = true
				judged = append(judged, s)
			}
		}
	}
	entityVerdicts, err := judgeDead(ctx, client, judged, time.Now(), deadOpts{window: flagDeviceDead.d, spelled: flagDeviceDead.raw, capped: true})
	if err != nil {
		return nil, nil, err
	}
	verdicts := map[string]deadVerdict{}
	kept := devices[:0]
	for _, d := range devices {
		if v, alive := judgeDevice(rc.EntitiesOfDevice(d.ID), hasState, entityVerdicts); !alive {
			verdicts[d.ID] = v
			kept = append(kept, d)
		}
	}
	return kept, verdicts, nil
}

// statesByEntityID reads /api/states for a judgement over a device's
// entities (`device ls --dead`, `device delete`'s idle guard, D-238, D-253).
// what prefixes the errors with the flag or command that asked.
func statesByEntityID(ctx context.Context, client interface {
	GetStates(ctx context.Context) ([]byte, error)
}, what string) (map[string]entityState, error) {
	data, err := client.GetStates(ctx)
	if err != nil {
		return nil, fmt.Errorf("%s: fetching states: %w", what, err)
	}
	var all []entityState
	if err = json.Unmarshal(data, &all); err != nil {
		return nil, fmt.Errorf("%s: parsing states: %w", what, err)
	}
	if err = degeneracy.Check("/api/states", &all); err != nil {
		return nil, err
	}
	byID := make(map[string]entityState, len(all))
	for _, s := range all {
		byID[s.EntityID] = s
	}
	return byID, nil
}
