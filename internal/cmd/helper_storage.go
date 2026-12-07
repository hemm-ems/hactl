package cmd

import (
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/hemm-ems/hactl/internal/backupfile"
	"github.com/hemm-ems/hactl/internal/config"
	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/policy"
)

// The storage route of `helper create` and `helper delete` (#180, D-239..D-243):
// Home Assistant's own collection API over the WebSocket, the route the UI
// takes. It needs no companion and works whatever configuration.yaml looks
// like — on an instance that writes `input_boolean:` inline, it is the only
// route there is.

// helperStorageReadback bounds how long a confirmed write waits for Home
// Assistant to show what it did. The registry entry appears and disappears
// with the collection change; the state is removed a moment later (oracle
// 2026-11-28: under a second). A var so a test of the warning need not wait.
var helperStorageReadback = 10 * time.Second

// validHelperSource refuses a --source that names neither route. There is no
// automatic choice (D-239): an empty flag is the default, yaml.
func validHelperSource(source string) error {
	switch source {
	case helperSourceYAML, helperSourceStorage:
		return nil
	}
	return fmt.Errorf("invalid --source %q: storage or yaml", source)
}

// validHelperStorageDomain refuses a domain the storage route has no
// collection for. All nine helper domains have one; input_button has nothing
// else.
func validHelperStorageDomain(domain string) error {
	if slices.Contains(helperDomains, domain) {
		return nil
	}
	return fmt.Errorf("invalid helper domain: %s. Allowed with --source storage: %s",
		domain, strings.Join(helperDomains, ", "))
}

// helperStorageNeedsRename reports whether the file's `name:` needs the second
// write (D-240): the create sends the key as the name, so a body without a
// name, or one whose name is the key, is done after one write.
func helperStorageNeedsRename(key string, body map[string]any) bool {
	name, ok := body["name"]
	if !ok {
		return false
	}
	s, isString := name.(string)
	return !isString || s != key
}

// helperStorageCreatePlan: create helper:<d>/<key>, plus edit on its config
// when the display name is a second write (D-242).
func helperStorageCreatePlan(domain, key string, rename bool) *writePlan {
	p := helperCreatePlan(domain, key)
	if rename {
		p.add(policy.Edit, policy.KindHelper, domain+"/"+key, "config")
	}
	return p
}

// helperStorageSession is one connection's worth of the reads the storage
// route makes: the WebSocket (collection, registry) and REST (states).
type helperStorageSession struct {
	ws     *haapi.WSClient
	client *haapi.Client
	cfg    *config.Config
}

func openHelperStorage(ctx context.Context) (*helperStorageSession, error) {
	cfg, err := sessionOf(ctx).Config()
	if err != nil {
		return nil, err
	}
	ws := haapi.NewWSClient(cfg.URL, cfg.Token)
	if err := ws.Connect(ctx); err != nil {
		return nil, fmt.Errorf("connecting to HA: %w", err)
	}
	return &helperStorageSession{ws: ws, client: sessionOf(ctx).restFor(cfg), cfg: cfg}, nil
}

func (s *helperStorageSession) close() { _ = s.ws.Close() }

// takenBy reports what already holds the address a storage create of
// <domain>/<key> would mint, or "" when nothing does (D-241). Home Assistant
// does not fail such a create: it suffixes the item id (`<key>_2`) or the
// entity_id (`<domain>.<key>_2`) and answers success, so the check is hactl's
// to make — and every source of a suffix is asked, because each one alone
// produces one (oracle 2026-11-28).
func (s *helperStorageSession) takenBy(ctx context.Context, domain, key string) (string, error) {
	entityID := domain + "." + key
	states, err := fetchDomainStates(ctx, s.client, entityID)
	if err != nil {
		return "", err
	}
	for _, st := range states {
		if st.EntityID == entityID {
			return entityID + " is in Home Assistant's states", nil
		}
	}
	entries, err := s.ws.EntityRegistryList(ctx)
	if err != nil {
		return "", fmt.Errorf("reading the entity registry: %w", err)
	}
	if e, ok := findEntityRegistryEntry(entries, entityID); ok {
		return fmt.Sprintf("the entity registry holds %s (platform %q)", entityID, e.Platform), nil
	}
	items, err := s.ws.HelperItemList(ctx, domain)
	if err != nil {
		return "", fmt.Errorf("listing %s storage helpers: %w", domain, err)
	}
	for _, it := range items {
		if haapi.HelperItemID(it) == key {
			return fmt.Sprintf("a storage %s helper with id %q exists", domain, key), nil
		}
	}
	if e, ok := helperRegistryEntry(entries, domain, key); ok {
		return fmt.Sprintf("the entity registry holds %s with platform %q and unique_id %q", e.EntityID, domain, key), nil
	}
	return "", nil
}

// helperRegistryEntry finds the registry entry a storage helper's entity has:
// platform <domain>, unique_id <item id>.
func helperRegistryEntry(entries []haapi.EntityRegistryEntry, domain, itemID string) (haapi.EntityRegistryEntry, bool) {
	for _, e := range entries {
		if e.Platform == domain && e.UniqueID == itemID {
			return e, true
		}
	}
	return haapi.EntityRegistryEntry{}, false
}

func (s *helperStorageSession) refuseTaken(ctx context.Context, domain, key string) error {
	holder, err := s.takenBy(ctx, domain, key)
	if err != nil {
		return err
	}
	if holder == "" {
		return nil
	}
	return fmt.Errorf("storage helper %q cannot be created as %s.%s: %s — Home Assistant would not refuse it, "+
		"it would create the helper under a suffixed id or entity_id (%s_2) instead",
		key, domain, key, holder, key)
}

// registeredHelperEntity waits for the registry entry of a storage item and
// returns its entity_id, or "" when none appeared within the read-back bound.
func (s *helperStorageSession) registeredHelperEntity(ctx context.Context, domain, itemID string) string {
	deadline := time.Now().Add(helperStorageReadback)
	for {
		entries, err := s.ws.EntityRegistryList(ctx)
		if err == nil {
			if e, ok := helperRegistryEntry(entries, domain, itemID); ok {
				return e.EntityID
			}
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return ""
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// runHelperCreateStorage is `helper create --source storage` (D-240, D-241).
// The input has been read and its key checked; body is the mapping under it.
func runHelperCreateStorage(ctx context.Context, w io.Writer, domain, key string, body map[string]any, size int) error {
	rename := helperStorageNeedsRename(key, body)
	note, err := checkWritePlan(ctx, w, !flagHelperConfirm, helperStorageCreatePlan(domain, key, rename))
	if err != nil {
		return err
	}

	s, err := openHelperStorage(ctx)
	if err != nil {
		return err
	}
	defer s.close()

	// The preview refuses what would come out suffixed, and the confirmed run
	// asks again here, right before it writes: between the two, anything may
	// have taken the address.
	if takenErr := s.refuseTaken(ctx, domain, key); takenErr != nil {
		return takenErr
	}

	writes := 1
	if rename {
		writes = 2
	}
	if !flagHelperConfirm {
		return dryRun("create helper").
			with("id", key).
			with("domain", domain).
			with("source", helperSourceStorage).
			with("entity_id", domain+"."+key).
			with("file", flagHelperFile).
			with("bytes", size).
			with("writes", writes).
			withPolicy(note).
			render(w)
	}

	// The first write names the helper by its key: Home Assistant mints the
	// item id, and the entity_id, from the name.
	fields := maps.Clone(body)
	fields["name"] = key
	item, err := s.ws.HelperItemCreate(ctx, domain, fields)
	if err != nil {
		return fmt.Errorf("creating storage helper %s/%s: %w", domain, key, err)
	}
	itemID := haapi.HelperItemID(item)

	if rename {
		// Update replaces the item, so the second write resends every field.
		if _, err := s.ws.HelperItemUpdate(ctx, domain, itemID, body); err != nil {
			return fmt.Errorf("storage helper %s/%s was created with %q as its name, but setting its name to %v failed: %w "+
				"(the helper exists; rename it in the UI or with `hactl ent rename`)", domain, itemID, key, body["name"], err)
		}
	}

	entityID := s.registeredHelperEntity(ctx, domain, itemID)
	res := done("create helper").
		with("id", itemID).
		with("domain", domain).
		with("source", helperSourceStorage).
		withIf(entityID != "", "entity_id", entityID).
		text("created storage helper %q (domain=%s)", itemID, domain)
	want := domain + "." + key
	switch {
	case itemID != key:
		res = res.warn("Home Assistant created the helper as %q, not %q — something took the id after the check", itemID, key)
	case entityID == "":
		res = res.warn("Home Assistant registered no entity for the helper within %s", helperStorageReadback)
	case entityID != want:
		res = res.warn("Home Assistant registered the entity as %s, not %s", entityID, want)
	}
	if entityID != "" {
		res = res.text("entity_id: %s", entityID)
	}
	return res.render(w)
}

// helperStorageTarget is a storage helper resolved for a delete.
type helperStorageTarget struct {
	item     haapi.HelperItem
	domain   string
	itemID   string
	entityID string // "" when the registry holds no entry for it
}

// isHelperEntityID reports whether ref has the entity_id form of a helper:
// `<helper domain>.<object_id>`.
func isHelperEntityID(ref string) bool {
	domain, obj, ok := strings.Cut(ref, ".")
	return ok && obj != "" && slices.Contains(helperDomains, domain)
}

// resolveStorageHelper resolves an entity_id to the storage item behind it
// (D-243): the registry entry of platform <domain> gives the item id as its
// unique_id, and the item must be in <domain>/list. `<domain>.<item id>` names
// the item too after its entity was renamed, as it does for `helper show`.
// Anything else is refused, naming what the entity_id is.
func (s *helperStorageSession) resolveStorageHelper(ctx context.Context, entityID string) (helperStorageTarget, error) {
	domain, obj, _ := strings.Cut(entityID, ".")
	entries, err := s.ws.EntityRegistryList(ctx)
	if err != nil {
		return helperStorageTarget{}, fmt.Errorf("reading the entity registry: %w", err)
	}
	items, err := s.ws.HelperItemList(ctx, domain)
	if err != nil {
		return helperStorageTarget{}, fmt.Errorf("listing %s storage helpers: %w", domain, err)
	}
	byID := func(id string) (haapi.HelperItem, bool) {
		for _, it := range items {
			if haapi.HelperItemID(it) == id {
				return it, true
			}
		}
		return nil, false
	}

	entry, registered := findEntityRegistryEntry(entries, entityID)
	switch {
	case registered && entry.Platform == domain:
		if it, ok := byID(entry.UniqueID); ok {
			return helperStorageTarget{item: it, domain: domain, itemID: entry.UniqueID, entityID: entityID}, nil
		}
		return helperStorageTarget{}, fmt.Errorf("%s is not a storage helper: its id %q is not in Home Assistant's "+
			"%s storage collection. A YAML helper is deleted through the companion, which did not resolve it "+
			"(is it reachable? hactl helper delete %s asks it by key); a restored ghost has no definition left to delete",
			entityID, entry.UniqueID, domain, entry.UniqueID)
	case registered:
		return helperStorageTarget{}, fmt.Errorf("%s is not a helper: its registry entry belongs to platform %q", entityID, entry.Platform)
	}
	if it, ok := byID(obj); ok {
		target := helperStorageTarget{item: it, domain: domain, itemID: obj}
		if e, ok := helperRegistryEntry(entries, domain, obj); ok {
			target.entityID = e.EntityID
		}
		return target, nil
	}
	return helperStorageTarget{}, fmt.Errorf("%w: the entity registry has no entity for it, and Home Assistant's %s "+
		"storage collection no item %q", refMiss("storage helper", entityID, "hactl helper ls"), domain, obj)
}

// helperStorageBackup writes the item as a `-f` file for `helper create
// --source storage` (D-243): `<id>: {fields}`. It goes to backups/helpers/,
// not backups/, so `auto rollback`'s pick of the newest backups/*.yaml can
// never take it for an automation.
func helperStorageBackup(dir string, t helperStorageTarget) (string, error) {
	body := maps.Clone(t.item)
	delete(body, "id")
	data, err := yaml.Marshal(map[string]any{t.itemID: body})
	if err != nil {
		return "", fmt.Errorf("rendering the backup: %w", err)
	}
	safeID := strings.ReplaceAll(t.itemID, string(os.PathSeparator), "_")
	return backupfile.Write(filepath.Join(dir, "backups", "helpers"), 0o600, data,
		func(stamp string) string { return fmt.Sprintf("%s_%s_%s.yaml", stamp, t.domain, safeID) })
}

// runHelperDeleteStorage is `helper delete` of a storage helper (D-243):
// backup, `<domain>/delete`, and a read-back that the registry entry and the
// state went with it. Home Assistant removes both itself, so there is no
// registry cleanup to send.
func runHelperDeleteStorage(ctx context.Context, w io.Writer, s *helperStorageSession, t helperStorageTarget) error {
	note, err := checkWritePlan(ctx, w, !flagHelperConfirm,
		deletePlan("delete helper", policy.KindHelper, t.domain+"/"+t.itemID, t.entityID))
	if err != nil {
		return err
	}
	if !flagHelperConfirm {
		return dryRun("delete helper").
			with("id", t.itemID).
			with("domain", t.domain).
			with("source", helperSourceStorage).
			withIf(t.entityID != "", "entity_id", t.entityID).
			with("backup", filepath.Join(s.cfg.Dir, "backups", "helpers")+string(os.PathSeparator)).
			withPolicy(note).
			render(w)
	}

	backup, err := helperStorageBackup(s.cfg.Dir, t)
	if err != nil {
		return fmt.Errorf("backing up storage helper %s/%s (nothing was deleted): %w", t.domain, t.itemID, err)
	}
	if err := s.ws.HelperItemDelete(ctx, t.domain, t.itemID); err != nil {
		return fmt.Errorf("deleting storage helper %s/%s (backup: %s): %w", t.domain, t.itemID, backup, err)
	}

	res := done("delete helper").
		with("id", t.itemID).
		with("domain", t.domain).
		with("source", helperSourceStorage).
		withIf(t.entityID != "", "entity_id", t.entityID).
		with("backup", backup).
		text("deleted storage helper %q (domain=%s)", t.itemID, t.domain).
		text("backup: %s — recreate with: hactl helper create %s --source storage -f %s --confirm", backup, t.domain, backup)
	if left := s.leftBehind(ctx, t); left != "" {
		res = res.warn("%s", left)
	}
	return res.render(w)
}

// leftBehind waits for the registry entry and the state of a deleted storage
// helper to go, and names what is still there after the read-back bound.
func (s *helperStorageSession) leftBehind(ctx context.Context, t helperStorageTarget) string {
	entityID := t.entityID
	if entityID == "" {
		entityID = t.domain + "." + t.itemID
	}
	deadline := time.Now().Add(helperStorageReadback)
	for {
		var left []string
		if entries, err := s.ws.EntityRegistryList(ctx); err != nil {
			left = append(left, "the entity registry could not be read back: "+err.Error())
		} else if _, ok := helperRegistryEntry(entries, t.domain, t.itemID); ok {
			left = append(left, "its registry entry is still there")
		}
		if states, err := fetchDomainStates(ctx, s.client, entityID); err != nil {
			left = append(left, "the states could not be read back: "+err.Error())
		} else if slices.ContainsFunc(states, func(st statesEnvelope) bool { return st.EntityID == entityID }) {
			left = append(left, "its state is still there")
		}
		if len(left) == 0 {
			return ""
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return fmt.Sprintf("Home Assistant deleted the helper, but after %s %s: %s",
				helperStorageReadback, entityID, strings.Join(left, "; "))
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// runHelperDeleteByEntityID resolves a storage helper by entity_id and deletes
// it over the WebSocket.
func runHelperDeleteByEntityID(ctx context.Context, w io.Writer, entityID string) error {
	s, err := openHelperStorage(ctx)
	if err != nil {
		return err
	}
	defer s.close()
	t, err := s.resolveStorageHelper(ctx, entityID)
	if err != nil {
		return err
	}
	return runHelperDeleteStorage(ctx, w, s, t)
}
