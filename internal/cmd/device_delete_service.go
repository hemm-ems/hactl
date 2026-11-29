package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/policy/reqmap"
)

// A device whose integration has no registry removal hook
// (`supports_remove_device` false) may still have its own removal: ZHA's
// zha.remove. `device delete` sends it in place of
// config/device_registry/remove, behind the same preview and checks (#226,
// D-290). The table is per integration, so another one is added after its
// own oracle; the ones known but not yet wired are deviceRemovalUnwired.

// deviceRemovalService is an integration's removal service.
type deviceRemovalService struct {
	// build returns the call for this device, or the refusal when the device
	// cannot be removed this way.
	build func(plan *deviceDeletePlan, entry *configEntry) (*deviceRemovalCall, error)
}

// deviceRemovalCall is one device's removal service call.
type deviceRemovalCall struct {
	domain, service string
	data            map[string]any
	// what is the preview's `removal` line after the service name
	// ("ieee 00:0d:…").
	what string
	undo string
}

// describe is the preview's and the result's `removal` line.
func (c *deviceRemovalCall) describe() string {
	if c == nil {
		return ""
	}
	return fmt.Sprintf("%s.%s (%s)", c.domain, c.service, c.what)
}

var deviceRemovalServices = map[string]deviceRemovalService{
	reqmap.ZHADomain: {build: zhaRemoveCall},
}

// deviceRemovalUnwired are the integrations the HA 2026.11.2 source shows
// with a removal of their own and no registry removal hook, that
// `device delete` does not send (D-290): each needs its own oracle first. The
// refusal names what Home Assistant offers for them.
var deviceRemovalUnwired = map[string]string{
	"zwave_js": "Z-Wave JS removes a node by exclusion, or a failed node with \"Remove failed device\" " +
		"(`zwave_js/remove_failed_node`), both in the Home Assistant UI; `device delete` does not send either yet.",
	"xiaomi_aqara": "The Xiaomi Aqara gateway removes a sub-device with its own action `xiaomi_aqara.remove_device` " +
		"(the device's sid and the gateway's `gw_mac`); `device delete` does not call it yet, and calling it " +
		"directly skips this command's reference and idle checks.",
	"guardian": "Guardian unpairs a paired sensor with its own action `guardian.unpair_sensor` (the valve " +
		"controller's device and the sensor's `uid`); `device delete` does not call it yet, and calling it directly " +
		"skips this command's reference and idle checks.",
}

// zhaGroupIdentifier matches the identifier of a ZHA group device:
// `<entry_id>_group_0x<4 hex>` (HA zha/helpers.py
// GROUP_DEVICE_IDENTIFIER_SUFFIX, _GROUP_ID_RE).
var zhaGroupIdentifier = regexp.MustCompile(`_group_0x[0-9a-f]{4}$`)

// zhaNotLoaded is Home Assistant's answer to zha.remove while ZHA has no
// gateway (zha/strings.json exceptions.no_gateway).
const zhaNotLoaded = "ZHA is not loaded, so this action cannot be performed"

// zhaRemoveUndo is a ZHA removal's undo line (D-290).
const zhaRemoveUndo = "re-pair the device: ZHA asks it to leave the network and forgets it; when it joins again, " +
	"Home Assistant restores its old device id, name, area and labels from the registry's tombstone"

// zhaRemoveCall is zha.remove for a ZHA device (D-289, D-290): its IEEE
// address from its `zha` identifier. Refused, as ZHA itself would refuse or
// silently ignore it: a group device (its identifier is no IEEE address); a
// device without one; the coordinator, which ZHA never removes (zha
// gateway.py async_remove_device returns without an error) — every other ZHA
// device is linked via it (HA zha/helpers.py, via_device_id); and an entry
// that is not loaded, where ZHA has no gateway to ask.
func zhaRemoveCall(plan *deviceDeletePlan, entry *configEntry) (*deviceRemovalCall, error) {
	name, id := deviceUserFacingName(plan.device), plan.device.ID
	for _, pair := range plan.device.Identifiers {
		if len(pair) == 2 && pair[0] == reqmap.ZHADomain && zhaGroupIdentifier.MatchString(pair[1]) {
			return nil, fmt.Errorf("device %q (%s) is a ZHA group, not a Zigbee device: zha.remove does not remove it. "+
				"Remove the group in ZHA's group settings in the Home Assistant UI; its device and entities go with it", name, id)
		}
	}
	ieee, ok := reqmap.ZHAIEEE(plan.device.Identifiers)
	if !ok {
		return nil, fmt.Errorf("device %q (%s) carries no single IEEE address among its identifiers (%s), "+
			"and zha.remove names a device by it; nothing was removed", name, id, formatIdentifiers(plan.device.Identifiers))
	}
	var linked []string
	for _, d := range plan.devices {
		if _, zigbee := reqmap.ZHAIEEE(d.Identifiers); zigbee && d.ViaDeviceID == id {
			linked = append(linked, d.ID)
		}
	}
	if len(linked) > 0 {
		return nil, fmt.Errorf("device %q (%s) is the ZHA coordinator — %d ZHA device(s) are reached through it — and "+
			"ZHA does not remove its coordinator (it ignores the request); nothing was removed", name, id, len(linked))
	}
	if entry.State != "loaded" {
		return nil, fmt.Errorf("device %q (%s) is removed through ZHA, and its config entry %s is %s, not loaded; "+
			"Home Assistant answers zha.remove with %q. Nothing was removed",
			name, id, entry.EntryID, firstNonEmpty(entry.State, "in an unknown state"), zhaNotLoaded)
	}
	return &deviceRemovalCall{
		domain: reqmap.ZHADomain, service: "remove",
		data: map[string]any{"ieee": ieee},
		what: "ieee " + ieee,
		undo: zhaRemoveUndo,
	}, nil
}

// formatIdentifiers renders a device's identifiers as `<domain> <id>`
// pairs, for `device show` and the refusals.
func formatIdentifiers(ids [][]string) string {
	if len(ids) == 0 {
		return "none"
	}
	out := make([]string, 0, len(ids))
	for _, pair := range ids {
		out = append(out, strings.Join(pair, " "))
	}
	slices.Sort(out)
	return strings.Join(out, ", ")
}

// deviceRemovalWait bounds how long a confirmed run reads the registries
// after the removal service answered (D-292): ZHA answers before Home
// Assistant removes the device from the registry (a task it schedules), and
// how long that takes on a real house is unobserved.
var deviceRemovalWait = 30 * time.Second

// deviceRemovalPoll is the first interval between two reads; it doubles up
// to deviceRemovalPollMax.
var (
	deviceRemovalPoll    = 250 * time.Millisecond
	deviceRemovalPollMax = 2 * time.Second
)

// deviceRemovalClock is the wait's clock (the stats wait's kind), so a test
// can run the 30-second wait at once.
var deviceRemovalClock statsClock = realStatsClock{}

// deviceRemovalReadFailures is how many reads in a row may fail before the
// wait gives up.
const deviceRemovalReadFailures = 3

// runDeviceRemovalCall is the confirmed run of a routed device (D-292): the
// service is called once and never retried (CallServiceOnce), then the
// registries are read until the device and what it takes are gone, or
// deviceRemovalWait passes. A device that did not leave is reported as
// requested, never as removed, and the run exits 1.
func runDeviceRemovalCall(ctx context.Context, w io.Writer, client *haapi.Client, ws *haapi.WSClient, plan *deviceDeletePlan) error {
	name, call := deviceUserFacingName(plan.device), plan.call
	if _, err := client.CallServiceOnce(ctx, call.domain, call.service, call.data); err != nil {
		var status *haapi.HTTPStatusError
		if errors.As(err, &status) && status.Status >= 400 && status.Status < 500 {
			return fmt.Errorf("home assistant refused %s for device %q (%s): %w — nothing was removed",
				call.describe(), name, plan.device.ID, err)
		}
		return fmt.Errorf("%s for device %q (%s) failed: %w — it was sent once and not retried, and it may have "+
			"reached %s; check 'hactl device ls' before sending it again", call.describe(), name, plan.device.ID, err, call.domain)
	}
	devices, ents, readErr := waitDeviceGone(ctx, ws, plan)
	res := deviceDeleteResult(plan).with("removal", call.describe())
	stillThere := readErr != nil || slices.ContainsFunc(devices, func(d haapi.DeviceRegistryEntry) bool { return d.ID == plan.device.ID })
	if stillThere {
		why := "still in the device registry after " + formatRemovalWait(deviceRemovalWait)
		if readErr != nil {
			why = "the registries could not be read back: " + readErr.Error()
		}
		res.with("status", "requested").
			text("requested removal of device %s (%s) through %s: not yet gone — %s (check 'hactl device ls')",
				name, plan.device.ID, call.describe(), why)
		if err := res.render(w); err != nil {
			return err
		}
		return fmt.Errorf("device %q (%s) is not confirmed removed: %s accepted the request, and the device is %s. "+
			"%s also accepts, without an error, a request for an address its gateway does not know; check "+
			"'hactl device ls' before sending it again", name, plan.device.ID, call.describe(), why, call.domain)
	}
	res.with("status", "removed").
		text("removed device %s (%s) through %s: %d device(s), %d entities with it; %d entities detached",
			name, plan.device.ID, call.describe(), len(plan.removal.Devices), len(plan.removal.Entities), len(plan.removal.Detached))
	return deviceDeleteLeftovers(res, plan, devices, ents).render(w)
}

// waitDeviceGone reads both registries until none of the devices and
// entities the remove takes is there, or deviceRemovalWait passes; it
// returns the last read. A read that fails deviceRemovalReadFailures times in
// a row ends the wait with that error.
func waitDeviceGone(ctx context.Context, ws *haapi.WSClient, plan *deviceDeletePlan) ([]haapi.DeviceRegistryEntry, []haapi.EntityRegistryEntry, error) {
	clk := deviceRemovalClock
	deadline := clk.Now().Add(deviceRemovalWait)
	interval := deviceRemovalPoll
	var (
		devices []haapi.DeviceRegistryEntry
		ents    []haapi.EntityRegistryEntry
		fails   int
	)
	for {
		d, derr := ws.DeviceRegistryList(ctx)
		e, eerr := ws.EntityRegistryList(ctx)
		if err := errors.Join(derr, eerr); err != nil {
			if fails++; fails >= deviceRemovalReadFailures {
				return nil, nil, err
			}
		} else {
			fails, devices, ents = 0, d, e
			if !deviceRemovalLeft(plan, devices, ents) {
				return devices, ents, nil
			}
		}
		if ctx.Err() != nil {
			return devices, ents, ctx.Err()
		}
		now := clk.Now()
		if !now.Before(deadline) {
			if devices == nil && ents == nil {
				return nil, nil, fmt.Errorf("no read of the registries succeeded within %s", formatRemovalWait(deviceRemovalWait))
			}
			return devices, ents, nil
		}
		clk.Sleep(ctx, min(interval, deadline.Sub(now)))
		interval = min(interval*2, deviceRemovalPollMax)
	}
}

// deviceRemovalLeft reports whether a device or an entity the remove takes
// is still registered.
func deviceRemovalLeft(plan *deviceDeletePlan, devices []haapi.DeviceRegistryEntry, ents []haapi.EntityRegistryEntry) bool {
	for _, d := range devices {
		if slices.Contains(plan.removal.Devices, d.ID) {
			return true
		}
	}
	for _, e := range ents {
		if slices.Contains(plan.removal.Entities, e.EntityID) {
			return true
		}
	}
	return false
}

// formatRemovalWait prints the wait the way the manual states it.
func formatRemovalWait(d time.Duration) string {
	if d%time.Second == 0 {
		return fmt.Sprintf("%ds", d/time.Second)
	}
	return d.String()
}
