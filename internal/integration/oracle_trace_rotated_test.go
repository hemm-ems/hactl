//go:build integration

package integration

import (
	"context"
	"errors"
	"testing"

	"github.com/hemm-ems/hactl/internal/haapi"
)

// TestOracleTraceGetOfAVanishedRunIsNotFound is the oracle behind D-403
// (#297). `cache refresh` lists each automation's runs and then reads each;
// HA keeps a bounded number per automation, so a run listed a moment ago can
// be gone when trace/get asks. hactl counts such a run instead of warning,
// recognising it by HA's error code — so the code is the contract, asked of
// HA here: a run id HA does not hold answers `not_found`, both for an item
// HA knows and for one it does not.
//
// Observed first on the live house (HA 2026.11.3, 2026-12-08).
func TestOracleTraceGetOfAVanishedRunIsNotFound(t *testing.T) {
	inst, _ := getOracleHA(t)
	ws := oracleWS(t, inst)
	for _, item := range []string{"oracle_script_missing_target", "oracle_no_such_item"} {
		_, err := ws.TraceGet(context.Background(), "script", item, "00000000000000000000000000000000")
		var apiErr *haapi.APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("trace/get of a run HA does not hold (item %s): err = %v, want an *haapi.APIError", item, err)
		}
		if apiErr.Code != "not_found" {
			t.Errorf("trace/get of a run HA does not hold (item %s): code %q (%s), want not_found — "+
				"cache refresh would warn about every rotated run again", item, apiErr.Code, apiErr.Message)
		}
	}
}
