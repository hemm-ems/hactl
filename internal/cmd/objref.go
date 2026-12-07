package cmd

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/hemm-ems/hactl/internal/companion"
	"github.com/hemm-ems/hactl/internal/config"
	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/resolve"
)

// Object resolution — which automation, script or template entity a reference
// names — is Home Assistant's identity semantics, not CLI code, and lives in
// internal/resolve (H-17, D-395). This file is the command layer's half: the
// invocation's resolver over the clients it already holds, the live states
// read the way the listings read them, and the misses of the families whose
// candidates the commands gather themselves.

// resolver is the invocation's resolver over cfg's REST client and, for a
// caller that resolves a template reference, its companion.
func (s *Session) resolver(cfg *config.Config, cc *companion.Client) *resolve.Resolver {
	return newResolver(s.restFor(cfg), cc)
}

// newResolver is the resolver over a REST client and an optional companion,
// reading the live states through liveStates.
func newResolver(rest *haapi.Client, cc *companion.Client) *resolve.Resolver {
	return resolve.New(rest, cc, liveStates{rest})
}

// liveStates reads a domain's states for the resolver through
// fetchAutomations and fetchScripts — the H-21 decode the listings use — so a
// payload `auto ls` refuses, the resolver refuses with the same words.
type liveStates struct{ client *haapi.Client }

func (l liveStates) States(ctx context.Context, domain string) ([]resolve.State, error) {
	switch domain {
	case "automation":
		autos, err := fetchAutomations(ctx, l.client)
		if err != nil {
			return nil, err
		}
		out := make([]resolve.State, 0, len(autos))
		for _, a := range autos {
			out = append(out, resolve.State{EntityID: a.EntityID, ConfigID: a.Attributes.ID, Name: a.Attributes.FriendlyName, Restored: a.Attributes.Restored})
		}
		return out, nil
	case "script":
		scripts, err := fetchScripts(ctx, l.client)
		if err != nil {
			return nil, err
		}
		return scriptStates(scripts), nil
	}
	return nil, errors.New("no live states for domain " + domain)
}

// scriptStates is scripts as the resolver compares them.
func scriptStates(scripts []scriptEntity) []resolve.State {
	out := make([]resolve.State, 0, len(scripts))
	for _, sc := range scripts {
		out = append(out, resolve.State{EntityID: sc.EntityID, Name: sc.Attributes.FriendlyName})
	}
	return out
}

// The one shape of a miss and of an ambiguous reference (D-389).
//
// An identifier that named nothing used to be reported in five shapes —
// `area %q not found (use 'area ls' …)`, `unknown config entry %q`, `no such
// statistic: %s`, `unknown log ID: %s`, and the shape the object families
// used — and only the last carried the `not_found` class (D-383) or a near
// spelling. Every miss is built by internal/resolve now: Resolution.NotFound
// for a family whose candidates are in hand (the near spellings come from
// them), refMiss for one whose are not, and the helpers below for the
// families more than one command resolves. TestEveryIdentifierMissUsesTheSharedShape
// fails on a miss worded anywhere else.

// registryResolution is the resolve.Resolution of a registry family — area,
// floor, label, device, entity — whose candidates are an id and a name each.
func registryResolution(noun, family, ref string, n int, idName func(i int) (id, name string)) registryRes {
	cands := make([]resolve.Ref, 0, n)
	for i := range n {
		id, name := idName(i)
		var names []string
		if name != "" && name != id {
			names = []string{name}
		}
		cands = append(cands, resolve.Ref{Key: id, Names: names})
	}
	return registryRes{resolve.Resolution{
		Kind:  resolve.Kind{Noun: noun, Compared: noun + " ids and names", ListHint: "hactl " + family + " ls"},
		Ref:   ref,
		Cands: cands,
	}}
}

// registryRes is a registry family's resolve.Resolution, as the commands that
// gather a registry's rows themselves report a miss in it.
type registryRes struct{ resolve.Resolution }

//nolint:unparam // the device and floor call sites pass nil today; a cause is what NotFound takes
func (r registryRes) notFound(cause error) error { return r.NotFound(cause) }

// refMiss is a miss in a family whose candidates are not in hand: the shape of
// resolve.Resolution.NotFound without the near spellings.
func refMiss(noun, ref, listHint string) error {
	return resolve.Resolution{Kind: resolve.Kind{Noun: noun, ListHint: listHint}, Ref: ref}.NotFound(nil)
}

// areaMiss, labelMiss, entityRegistryMiss and configEntryMiss are the misses
// of the families more than one command resolves.
func areaMiss(areas []haapi.AreaEntry, ref string) error {
	return registryResolution("area", "area", ref, len(areas), func(i int) (string, string) {
		return areas[i].AreaID, areas[i].Name
	}).notFound(nil)
}

func labelMiss(labels []haapi.LabelEntry, ref string) error {
	return registryResolution("label", "label", ref, len(labels), func(i int) (string, string) {
		return labels[i].LabelID, labels[i].Name
	}).NotFound(nil)
}

func entityRegistryMiss(entries []haapi.EntityRegistryEntry, ref string) error {
	r := registryResolution("entity", "ent", ref, len(entries), func(i int) (string, string) {
		return entries[i].EntityID, ""
	})
	r.Kind.Compared = "entity_ids in the entity registry"
	return r.NotFound(nil)
}

func configEntryMiss(entries []configEntry, ref string) error {
	r := resolve.Resolution{
		Kind: resolve.Kind{Noun: "config entry", Compared: "entry ids and titles", ListHint: "hactl config entries"},
		Ref:  ref,
	}
	for _, e := range entries {
		var names []string
		if e.Title != "" {
			names = []string{e.Title}
		}
		r.Cands = append(r.Cands, resolve.Ref{Key: e.EntryID, Names: names})
	}
	return r.NotFound(nil)
}

// entityStateMiss is Home Assistant's 404 for /api/states/<entity_id>: no
// entity by that id has a live state. compared says what was asked — the live
// states, and whatever else the command looked in (history, statistics);
// widen is how the caller could look further, or "".
func entityStateMiss(entityID, compared, widen string, cause error) error {
	hint := fmt.Sprintf("hactl ent ls --pattern '*%s*'", lastIDSegment(entityID))
	if widen != "" {
		hint += ", or " + widen
	}
	return resolve.Resolution{Kind: resolve.Kind{Noun: "entity", Compared: compared, ListHint: hint}, Ref: entityID}.NotFound(cause)
}

// companionMiss turns the companion's 404 for a reference into the shared
// miss, carrying the companion's own text, and returns nil for any other
// error: a 403, a 5xx, an unreachable companion, a companion without the route
// (aiohttp's bare 404) are not statements about the reference.
func companionMiss(noun, ref, listHint string, err error) error {
	var se *haapi.HTTPStatusError
	if !errors.As(err, &se) || se.Status != http.StatusNotFound || isBareRouteMiss(err) {
		return nil
	}
	path, _, _ := strings.Cut(se.Path, "?")
	return resolve.Resolution{Kind: resolve.Kind{Noun: noun, ListHint: listHint}, Ref: ref, Said: se.Body, Route: strings.TrimSpace(se.Method + " " + path)}.NotFound(err)
}

// helperRefError is the companion's refusal of a helper reference as the
// shared shape: its 404 is a miss, and its 409 for a bare id two storage
// domains share ("Helper id 'x' is ambiguous across storage-backed domains:
// a, b. Retry with the full entity_id …", routes/helpers.py) is an ambiguous
// reference naming each entity_id. nil for any other error.
func helperRefError(helperID string, err error) error {
	if miss := companionMiss("helper", helperID, "hactl helper ls", err); miss != nil {
		return miss
	}
	var se *haapi.HTTPStatusError
	if !errors.As(err, &se) || se.Status != http.StatusConflict || !strings.Contains(se.Body, "is ambiguous across") {
		return nil
	}
	_, rest, _ := strings.Cut(se.Body, "domains: ")
	list, _, _ := strings.Cut(rest, ". ")
	var labels []string
	for d := range strings.SplitSeq(list, ",") {
		if d = strings.TrimSpace(d); d != "" {
			labels = append(labels, d+"."+helperID)
		}
	}
	if len(labels) < 2 {
		labels = []string{se.Body}
	}
	return resolve.AmbiguousRef("helper", helperID, labels)
}

// serviceMiss is a service Home Assistant does not register (GET /api/services
// lists no such domain.service). No hactl command lists services; Home
// Assistant's own UI does.
func serviceMiss(domain, service string) error {
	return resolve.Resolution{
		Kind: resolve.Kind{
			Noun: "service", Compared: "the services Home Assistant registers",
			ListHint: "Developer Tools → Actions in Home Assistant",
		},
		Ref: domain + "." + service,
	}.NotFound(nil)
}

// ambiguousRef is resolve.AmbiguousRef for the families whose candidates the
// commands gather themselves (a device name two devices carry).
func ambiguousRef(noun, ref string, labels []string) error {
	return resolve.AmbiguousRef(noun, ref, labels)
}
