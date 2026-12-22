//go:build companion_discovery

package companiontest_discovery

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hemm-ems/hactl/internal/companion"
	"github.com/hemm-ems/hactl/internal/companiontestutil"
	"github.com/hemm-ems/hactl/internal/haapi"
)

// TestRelatedEntityThroughDiscoveredIngress reads the same related-graph fixture
// the companion tier reads, and deliberately does NOT re-establish it the way
// internal/companiontest's requireRelatedFixture has to. The fixture is only
// unstable where Home Assistant can rewrite the .storage files it lives in, and
// this stack's docker-compose.yaml has no homeassistant service: the companion is
// the only writer of /config here, so what TestMain seeded stays seeded. If a HA
// container is ever added to this tier, this test needs that guard too.
func TestRelatedEntityThroughDiscoveredIngress(t *testing.T) {
	fakeSup.SetRequireSession(true)
	defer fakeSup.SetRequireSession(false)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	ws := haapi.NewWSClient(fakeSup.BaseURL(), "any-token-accepted")
	if err := ws.Connect(ctx); err != nil {
		t.Fatalf("WSClient.Connect: %v", err)
	}
	defer ws.Close() //nolint:errcheck

	cfg := minimalConfig(fakeSup.BaseURL())
	url, err := companion.Discover(ctx, cfg, ws)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}

	plain := companion.New(url, "any-token-accepted")
	if _, relErr := plain.RelatedEntity(ctx, companiontestutil.RelatedSourceEntityID, false); relErr == nil {
		t.Fatal("plain RelatedEntity unexpectedly succeeded without Ingress auth")
	} else if !strings.Contains(relErr.Error(), "401") {
		t.Fatalf("plain RelatedEntity error = %v, want 401", relErr)
	}

	authed := companion.New(url, "any-token-accepted").WithIngressAuth(ws)
	source, err := authed.RelatedEntity(ctx, companiontestutil.RelatedSourceEntityID, false)
	if err != nil {
		t.Fatalf("RelatedEntity source through Ingress: %v", err)
	}
	assertRelatedEntry(t, source.Related,
		companiontestutil.RelatedGeneratedEntityID,
		"config-entry-reference",
		"config_entry="+companiontestutil.RelatedGeneratedConfigEntryID,
	)
	// Companions up to v2026.12.3 name only the file; later ones name the
	// smallest node holding both entities (hactl-companion D-31). This tier runs
	// against both, so both exact answers are right.
	assertRelatedEntry(t, source.Related,
		companiontestutil.RelatedYAMLPeerEntityID,
		"yaml-reference",
		"configuration.yaml",
		"configuration.yaml:hactl_related_graph.exact_pair",
	)

	reverse, err := authed.RelatedEntity(ctx, companiontestutil.RelatedGeneratedEntityID, false)
	if err != nil {
		t.Fatalf("RelatedEntity reverse through Ingress: %v", err)
	}
	assertRelatedEntry(t, reverse.Related,
		companiontestutil.RelatedSourceEntityID,
		"referenced-entity",
		"config_entry="+companiontestutil.RelatedGeneratedConfigEntryID,
	)
}

func assertRelatedEntry(t *testing.T, entries []companion.RelatedEntityEntry, entityID, relationship string, details ...string) {
	t.Helper()
	for _, entry := range entries {
		if entry.EntityID == entityID && entry.Relationship == relationship && slices.Contains(details, entry.Detail) {
			return
		}
	}
	t.Fatalf("missing related entry entity=%q relationship=%q detail in %q in %+v", entityID, relationship, details, entries)
}
