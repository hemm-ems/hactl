package haapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"

	"github.com/hemm-ems/hactl/internal/degeneracy"
)

// FlowResult represents a response from the config entries flow API.
type FlowResult struct {
	DataSchema  []SchemaField     `json:"-"`
	MenuOptions []MenuOption      `json:"-"`
	Errors      map[string]string `json:"errors,omitempty"`
	Result      json.RawMessage   `json:"result,omitempty"`
	FlowID      string            `json:"flow_id"`
	Type        string            `json:"type"` // "form", "create_entry", "abort", "external", "menu"
	StepID      string            `json:"step_id"`
	Handler     string            `json:"handler"`
	Title       string            `json:"title"`
	Description string            `json:"description_placeholders,omitempty"`
	// Reason is an abort's reason key, and Placeholders the values HA fills
	// into the step's or the reason's translated text.
	Reason       string         `json:"reason,omitempty"`
	Placeholders map[string]any `json:"-"`
	// NextFlow is the [flow type, flow id] a finished fix flow hands over to.
	NextFlow []string `json:"next_flow,omitempty"`
}

// MenuOption is one choice of a "menu" flow step, submitted back as
// {"next_step_id": ID}. Label carries the human wording when HA sent one.
type MenuOption struct {
	ID    string
	Label string
}

// SchemaField describes one field in a flow step's data schema.
type SchemaField struct {
	Default  any    `json:"default,omitempty"`
	Name     string `json:"name"`
	Type     string `json:"type,omitempty"` // "string", "integer", "boolean", "float", "select", "expandable", etc.
	Required bool   `json:"required"`
	// Options carries a select field's submittable values. HA sends plain
	// strings or [value, label] pairs; both normalize to the value.
	Options []string `json:"options,omitempty"`
	// Schema holds the nested fields of an "expandable" section. When set, the
	// field's values must be submitted nested under Name, e.g. {"advanced": {...}}.
	Schema []SchemaField `json:"schema,omitempty"`
	// Suggested is the value HA proposes for this field —
	// `description.suggested_value` on the wire. For an OPTIONS flow it is the
	// entry's current configuration, which is the whole difference between an
	// options flow and a fresh config flow: `config show --probe-options-flow`
	// exists to surface exactly this. It was on the wire and decoded nowhere,
	// so `flow-inspect --options` rendered an empty Default column beside a
	// field whose current value HA had just sent (#83).
	Suggested any `json:"suggested_value,omitempty"`
	// Selector is the KIND of selector HA wrapped this field in — "number",
	// "select", "entity", "device", "template", … — read from the single key of
	// the `selector` object. A modern HA schema types its fields this way and
	// leaves `type` empty, so every selector-backed field rendered as the
	// fallback "string": a number, a 28-value enum, an entity picker and a
	// device picker were indistinguishable in the table while --json carried
	// the difference (#82).
	Selector string `json:"selector,omitempty"`
}

// flowRawResponse is the raw shape of the HA flow API response, used for parsing.
type flowRawResponse struct {
	DataSchema []json.RawMessage `json:"data_schema"`
	// MenuOptions stays raw at this layer: HA sends either []string or
	// {step_id: label}, and no live probe can enumerate which one a given
	// integration picks — parseMenuOptions accepts the union (cf. D-8's
	// tolerant-superset discriminator; a probe answering "list" would only
	// narrow the fixture).
	MenuOptions json.RawMessage   `json:"menu_options"`
	Errors      map[string]string `json:"errors"`
	Result      json.RawMessage   `json:"result"`
	FlowID      string            `json:"flow_id"`
	Type        string            `json:"type"`
	StepID      string            `json:"step_id"`
	Handler     string            `json:"handler"`
	Title       string            `json:"title"`
	Reason      string            `json:"reason"`
	// Placeholders is null on most steps.
	Placeholders map[string]any `json:"description_placeholders"`
	NextFlow     []string       `json:"next_flow"`
}

// parseMenuOptions normalizes both wire shapes of menu_options. The list form
// keeps HA's order; the map form is sorted by id before anything renders it
// (H-16 — a map walk is made canonical here, at the parse, not at each caller).
func parseMenuOptions(raw json.RawMessage) []MenuOption {
	if len(raw) == 0 {
		return nil
	}
	var ids []string
	if err := json.Unmarshal(raw, &ids); err == nil {
		out := make([]MenuOption, 0, len(ids))
		for _, id := range ids {
			out = append(out, MenuOption{ID: id})
		}
		return out
	}
	var labeled map[string]string
	if err := json.Unmarshal(raw, &labeled); err != nil {
		return nil
	}
	ids = make([]string, 0, len(labeled))
	for id := range labeled {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]MenuOption, 0, len(ids))
	for _, id := range ids {
		out = append(out, MenuOption{ID: id, Label: labeled[id]})
	}
	return out
}

// parseFlowResult converts raw JSON into a FlowResult with parsed schema.
func parseFlowResult(data []byte) (*FlowResult, error) {
	var raw flowRawResponse
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parsing flow response: %w", err)
	}

	result := &FlowResult{
		FlowID:  raw.FlowID,
		Type:    raw.Type,
		StepID:  raw.StepID,
		Handler: raw.Handler,
		Title:   raw.Title,
		Errors:  raw.Errors,
		Result:  raw.Result,

		Reason:       raw.Reason,
		Placeholders: raw.Placeholders,
		NextFlow:     raw.NextFlow,
	}

	result.DataSchema = parseSchemaFields(raw.DataSchema)
	result.MenuOptions = parseMenuOptions(raw.MenuOptions)

	// A flow step that decoded to nothing must not read as a step hactl simply
	// does not handle: without a type there is no form, no create_entry and no
	// abort, and `config flow-start` would print an empty form as progress.
	if err := degeneracy.Check("config_entries flow response", result); err != nil {
		return nil, err
	}

	return result, nil
}

// parseSchemaFields parses a list of raw schema-field JSON objects into
// SchemaFields, recursing into the nested "schema" of expandable sections so
// callers can see (and hint at) the fields that must be nested.
func parseSchemaFields(rawFields []json.RawMessage) []SchemaField {
	var fields []SchemaField
	for _, fieldRaw := range rawFields {
		var field struct {
			Default     any               `json:"default"`
			Name        string            `json:"name"`
			Type        string            `json:"type"`
			Required    bool              `json:"required"`
			Options     []json.RawMessage `json:"options"`
			Schema      []json.RawMessage `json:"schema"`
			Selector    json.RawMessage   `json:"selector"`
			Description struct {
				SuggestedValue any `json:"suggested_value"`
			} `json:"description"`
		}
		if err := json.Unmarshal(fieldRaw, &field); err != nil {
			continue
		}
		kind, selOptions := parseSelector(field.Selector)
		sf := SchemaField{
			Name:      field.Name,
			Required:  field.Required,
			Type:      field.Type,
			Default:   field.Default,
			Options:   parseSelectOptions(field.Options),
			Suggested: field.Description.SuggestedValue,
			Selector:  kind,
		}
		// A select selector carries its choices inside the selector rather than
		// beside it, and those are the SUBMITTABLE values — the same thing the
		// top-level `options` list holds for the older shape. One list, so the
		// renderer that already prints choices prints these too.
		if len(sf.Options) == 0 {
			sf.Options = selOptions
		}
		if len(field.Schema) > 0 {
			sf.Schema = parseSchemaFields(field.Schema)
		}
		fields = append(fields, sf)
	}
	return fields
}

// parseSelector reads the KIND of selector a field is wrapped in, and a select
// selector's submittable values.
//
// HA sends `"selector": {"<kind>": {…}}` — exactly one key, and that key IS the
// kind. Reading it rather than matching a list of known kinds is the point: a
// selector HA adds next month types its field correctly here without anybody
// touching this function, and the alternative (a hand-written map) is the shape
// that made every one of them render as "string" (#82).
//
// The inner object is only inspected for `select`, whose `options` are the
// values a caller may submit. Everything else about a selector — a number's
// min/max, an entity picker's domain filter — is a constraint hactl does not
// enforce and would only be repeating.
func parseSelector(raw json.RawMessage) (kind string, options []string) {
	if len(raw) == 0 {
		return "", nil
	}
	var wrapper map[string]json.RawMessage
	if err := json.Unmarshal(raw, &wrapper); err != nil || len(wrapper) != 1 {
		return "", nil
	}
	var inner json.RawMessage
	for k, v := range wrapper {
		kind, inner = k, v
	}
	if kind != "select" {
		return kind, nil
	}
	var sel struct {
		Options []json.RawMessage `json:"options"`
	}
	if err := json.Unmarshal(inner, &sel); err != nil {
		return kind, nil
	}
	return kind, parseSelectOptions(sel.Options)
}

// parseSelectOptions normalizes a select's options to their submittable
// values. HA sends plain strings or [value, label] pairs; anything else in
// the array is skipped rather than failing the whole schema.
func parseSelectOptions(raw []json.RawMessage) []string {
	var out []string
	for _, o := range raw {
		var s string
		if err := json.Unmarshal(o, &s); err == nil {
			out = append(out, s)
			continue
		}
		var pair []any
		if err := json.Unmarshal(o, &pair); err == nil && len(pair) > 0 {
			if v, ok := pair[0].(string); ok {
				out = append(out, v)
			}
			continue
		}
		// The third shape, which a select SELECTOR uses:
		// {"value": "battery", "label": "Battery"}. Only the value is
		// submittable, so only the value is kept.
		var obj struct {
			Value string `json:"value"`
		}
		if err := json.Unmarshal(o, &obj); err == nil && obj.Value != "" {
			out = append(out, obj.Value)
		}
	}
	return out
}

// DeleteConfigEntry deletes a config entry by ID.
// DELETE /api/config/config_entries/entry/<entryID>
func (c *Client) DeleteConfigEntry(ctx context.Context, entryID string) ([]byte, error) {
	return c.doDelete(ctx, "/api/config/config_entries/entry/"+url.PathEscape(entryID))
}

// StartOptionsFlow starts an options flow for an existing config entry.
// POST /api/config/config_entries/options/flow with {"handler": entryID}
func (c *Client) StartOptionsFlow(ctx context.Context, entryID string) ([]byte, error) {
	body := map[string]string{"handler": entryID}
	return c.doPost(ctx, "/api/config/config_entries/options/flow", body)
}

// StartOptionsFlowOnce is like StartOptionsFlow but does not retry on 5xx.
// Retrying a POST that starts a flow can leave several flows dangling (one per
// attempt) while only one gets aborted, so the read-only probe in `config show`
// uses this single-shot variant.
// POST /api/config/config_entries/options/flow with {"handler": entryID}
func (c *Client) StartOptionsFlowOnce(ctx context.Context, entryID string) ([]byte, error) {
	body := map[string]string{"handler": entryID}
	return c.doPostOnce(ctx, "/api/config/config_entries/options/flow", body)
}

// StartConfigFlowOnce is like StartConfigFlow but does not retry on 5xx.
// When an integration fails to load (e.g. missing dependency), HA returns 500
// and retrying just wastes time. Use this for interactive/CLI flows.
func (c *Client) StartConfigFlowOnce(ctx context.Context, domain string) ([]byte, error) {
	body := map[string]string{"handler": domain}
	return c.doPostOnce(ctx, "/api/config/config_entries/flow", body)
}

// ConfigFlowHandlers lists the integration domains that expose a config flow —
// HA's own authority on what StartConfigFlow will accept. Unlike manifest/list
// (which reports only the integrations HA has currently *loaded*), this includes
// every installable integration with a config flow, loaded or not, so a dry run
// resolving a not-yet-configured domain accepts exactly what the confirmed run
// would.
// GET /api/config/config_entries/flow_handlers
func (c *Client) ConfigFlowHandlers(ctx context.Context) ([]string, error) {
	data, err := c.doGet(ctx, "/api/config/config_entries/flow_handlers")
	if err != nil {
		return nil, err
	}
	var handlers []string
	if err := json.Unmarshal(data, &handlers); err != nil {
		return nil, fmt.Errorf("parsing config flow handlers: %w", err)
	}
	return handlers, nil
}

// StepFlow submits data to advance a config/options flow.
// If options is true: POST /api/config/config_entries/options/flow/<flow_id>
// If options is false: POST /api/config/config_entries/flow/<flow_id>
func (c *Client) StepFlow(ctx context.Context, flowID string, options bool, data json.RawMessage) ([]byte, error) {
	if data == nil {
		data = json.RawMessage("{}")
	}
	path := "/api/config/config_entries/flow/" + flowID
	if options {
		path = "/api/config/config_entries/options/flow/" + flowID
	}
	return c.doPost(ctx, path, data)
}

// InspectFlow retrieves the current state of a flow.
// If options is true: GET /api/config/config_entries/options/flow/<flow_id>
// If options is false: GET /api/config/config_entries/flow/<flow_id>
func (c *Client) InspectFlow(ctx context.Context, flowID string, options bool) ([]byte, error) {
	path := "/api/config/config_entries/flow/" + flowID
	if options {
		path = "/api/config/config_entries/options/flow/" + flowID
	}
	return c.doGet(ctx, path)
}

// ParseFlowResult parses raw flow API response bytes into a structured FlowResult.
func ParseFlowResult(data []byte) (*FlowResult, error) {
	return parseFlowResult(data)
}

// AbortOptionsFlow deletes (aborts) an in-progress options flow. A read-only
// options-flow inspection starts a flow to read its schema; aborting it keeps
// the inspection from leaving a dangling flow behind in HA.
// DELETE /api/config/config_entries/options/flow/<flowID>
func (c *Client) AbortOptionsFlow(ctx context.Context, flowID string) error {
	_, err := c.doDelete(ctx, "/api/config/config_entries/options/flow/"+url.PathEscape(flowID))
	return err
}

// StartRepairFlow starts the fix flow of a repair issue. Home Assistant
// answers 400 for an issue it does not have or that is not fixable
// (TestOracleRepairFlow). Never retried: the first step may already write.
// POST /api/repairs/issues/fix with {"handler": domain, "issue_id": issueID}
// Source: https://github.com/home-assistant/core/blob/dev/homeassistant/components/repairs/websocket_api.py
func (c *Client) StartRepairFlow(ctx context.Context, domain, issueID string) ([]byte, error) {
	return c.doPostOnce(ctx, "/api/repairs/issues/fix", map[string]string{"handler": domain, "issue_id": issueID})
}

// StepRepairFlow submits data to a fix flow's current step. Never retried: a
// step is the repair itself.
// POST /api/repairs/issues/fix/<flowID>
func (c *Client) StepRepairFlow(ctx context.Context, flowID string, data any) ([]byte, error) {
	return c.doPostOnce(ctx, "/api/repairs/issues/fix/"+url.PathEscape(flowID), data)
}

// AbortRepairFlow drops an unfinished fix flow; the issue stays open.
// DELETE /api/repairs/issues/fix/<flowID>
func (c *Client) AbortRepairFlow(ctx context.Context, flowID string) error {
	_, err := c.doDelete(ctx, "/api/repairs/issues/fix/"+url.PathEscape(flowID))
	return err
}

// GetConfigEntryDiagnostics downloads the diagnostics dump for a config entry.
// GET /api/diagnostics/config_entry/<entryID>
//
// The dump is produced by the integration's diagnostics platform, which is
// responsible for redacting secrets, so it is the HA-blessed way to read an
// entry's data/options (the config_entries API deliberately omits them).
// Returns a 404 error when the integration ships no diagnostics platform (many
// custom integrations don't), and requires an admin token.
// Source: https://github.com/home-assistant/core/blob/dev/homeassistant/components/diagnostics/__init__.py
func (c *Client) GetConfigEntryDiagnostics(ctx context.Context, entryID string) ([]byte, error) {
	return c.doGet(ctx, "/api/diagnostics/config_entry/"+url.PathEscape(entryID))
}
