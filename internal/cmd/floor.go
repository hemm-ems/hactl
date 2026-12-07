package cmd

import (
	"context"
	"fmt"
	"io"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/hemm-ems/hactl/internal/config"
	"github.com/hemm-ems/hactl/internal/format"
	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/policy"
)

var floorCmd = family(&cobra.Command{
	Use:   "floor",
	Short: "Manage floors",
	Long:  "List, create, and delete Home Assistant floors.",
})

var floorLsCmd = &cobra.Command{
	Use:   "ls",
	Args:  takesNone(),
	Short: "List all floors",
	Long:  "Show all floors registered in Home Assistant.",
	RunE: func(cmd *cobra.Command, args []string) error {
		return runFloorLs(cmd.Context(), cmd.OutOrStdout())
	},
}

var flagFloorIcon string
var flagFloorLevel int
var flagFloorConfirm bool

var floorCreateCmd = &cobra.Command{
	Use:   "create <name>",
	Short: "Create a new floor (dry-run by default)",
	Long:  "Create a floor in the Home Assistant floor registry.",
	Args:  takes(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runFloorCreate(cmd.Context(), cmd.OutOrStdout(), args[0], levelFromFlags(cmd))
	},
}

// levelFromFlags reads --level as the optional value it is: the level the
// caller gave, or nil when they gave none.
//
// `if flagFloorLevel != 0` cannot tell `--level 0` from no --level at all, so
// the most common real level there is — HA's convention for a ground floor,
// and the manual's own canonical example — was dropped from the request and
// from the preview, and the floor came back with `level: null`. 0 is a value
// here, not an absence; only cobra knows which the caller meant, and it knows
// it as Changed(). HA distinguishes the two on its side
// (TestOracleFloorLevelZeroIsStored), which is what makes the distinction
// worth carrying.
func levelFromFlags(cmd *cobra.Command) *int {
	if !cmd.Flags().Changed("level") {
		return nil
	}
	level := flagFloorLevel
	return &level
}

var floorDeleteCmd = &cobra.Command{
	Use:   "delete <floor_id>",
	Short: "Delete a floor (dry-run by default)",
	Long:  "Delete a floor from the Home Assistant floor registry. Use --confirm to apply.",
	Args:  takes(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runFloorDelete(cmd.Context(), cmd.OutOrStdout(), args[0])
	},
}

func init() {
	floorCreateCmd.Flags().StringVar(&flagFloorIcon, "icon", "", "floor icon (e.g. mdi:home-floor-1)")
	floorCreateCmd.Flags().IntVar(&flagFloorLevel, "level", 0, "floor level number")
	floorCreateCmd.Flags().BoolVar(&flagFloorConfirm, "confirm", false, "actually create (default is dry-run)")
	floorDeleteCmd.Flags().BoolVar(&flagFloorConfirm, "confirm", false, "actually delete (default is dry-run)")
	floorCmd.AddCommand(floorLsCmd, floorCreateCmd, floorDeleteCmd)
	rootCmd.AddCommand(floorCmd)
}

func runFloorLs(ctx context.Context, w io.Writer) error {
	cfg, err := config.Load(flagDir)
	if err != nil {
		return err
	}

	ws := haapi.NewWSClient(cfg.URL, cfg.Token)
	if connErr := ws.Connect(ctx); connErr != nil {
		return fmt.Errorf("connecting to HA: %w", connErr)
	}
	defer func() { _ = ws.Close() }()

	floors, err := ws.FloorRegistryList(ctx)
	if err != nil {
		return fmt.Errorf("fetching floors: %w", err)
	}

	if len(floors) == 0 {
		return emitEmptyList(w, "no floors")
	}

	tbl := &format.Table{
		Headers: []string{"floor_id", "name", "level", "icon"},
		Rows:    make([][]string, len(floors)),
	}
	for i, f := range floors {
		levelStr := ""
		if f.Level != nil {
			levelStr = strconv.Itoa(*f.Level)
		}
		tbl.Rows[i] = []string{
			f.FloorID,
			f.Name,
			levelStr,
			f.Icon,
		}
	}

	return tbl.Render(w, format.RenderOpts{
		Top:     topRows(),
		Full:    flagFull,
		JSON:    flagJSON,
		Compact: true,
	})
}

func runFloorCreate(ctx context.Context, w io.Writer, name string, level *int) error {
	// Before the plan, so the preview fails exactly where --confirm would
	// (H-2). See requireRegistryName for why this cannot wait for HA's answer.
	if err := requireRegistryName("floor", name); err != nil {
		return err
	}

	// The plan (H-29), checked in the preview and again before the write:
	// Home Assistant mints the floor id, so create on every floor id (D-75).
	note, err := checkWritePlan(w, !flagFloorConfirm, newWritePlan("create floor").addKindWide(policy.Create, policy.KindFloor, ""))
	if err != nil {
		return err
	}

	if !flagFloorConfirm {
		plan := dryRun("create floor").with("name", name)
		if level != nil {
			// Not withIf: its value argument is evaluated eagerly, so a nil
			// level cannot be dereferenced inside the call.
			plan = plan.with("level", *level)
		}
		return plan.
			withIf(flagFloorIcon != "", "icon", flagFloorIcon).
			withPolicy(note).
			render(w)
	}

	cfg, err := config.Load(flagDir)
	if err != nil {
		return err
	}

	ws := haapi.NewWSClient(cfg.URL, cfg.Token)
	if connErr := ws.Connect(ctx); connErr != nil {
		return fmt.Errorf("connecting to HA: %w", connErr)
	}
	defer func() { _ = ws.Close() }()

	entry, err := ws.FloorRegistryCreate(ctx, name, flagFloorIcon, level)
	if err != nil {
		return fmt.Errorf("creating floor: %w", err)
	}

	return done("create floor").
		with("floor_id", entry.FloorID).
		with("name", entry.Name).
		withIf(level != nil, "level", flagFloorLevel).
		withIf(flagFloorIcon != "", "icon", flagFloorIcon).
		text("created floor %q (id=%s)", entry.Name, entry.FloorID).
		render(w)
}

func runFloorDelete(ctx context.Context, w io.Writer, floorID string) error {
	cfg, err := config.Load(flagDir)
	if err != nil {
		return err
	}

	ws := haapi.NewWSClient(cfg.URL, cfg.Token)
	if connErr := ws.Connect(ctx); connErr != nil {
		return fmt.Errorf("connecting to HA: %w", connErr)
	}
	defer func() { _ = ws.Close() }()

	floors, err := ws.FloorRegistryList(ctx)
	if err != nil {
		return fmt.Errorf("fetching floors: %w", err)
	}
	entry, ok := resolveRegistryTarget(floorID, floors, func(f haapi.FloorEntry) (string, string) {
		return f.FloorID, f.Name
	})
	if !ok {
		return registryResolution("floor", "floor", floorID, len(floors), func(i int) (string, string) {
			return floors[i].FloorID, floors[i].Name
		}).notFound(nil)
	}

	// The plan (H-29): the floor, and every area on it — the cascade as a
	// deliberate superset, enumerated from the area registry exactly as the
	// request layer maps the delete (D-76).
	plan := newWritePlan("delete floor").addRequestMapping(ctx, registryDeleteRequest(policy.KindFloor, entry.FloorID))
	note, err := checkWritePlan(w, !flagFloorConfirm, plan)
	if err != nil {
		return err
	}

	if !flagFloorConfirm {
		return dryRun("delete floor").
			with("floor_id", entry.FloorID).
			with("name", entry.Name).
			withPolicy(note).
			render(w)
	}

	if err := ws.FloorRegistryDelete(ctx, entry.FloorID); err != nil {
		return fmt.Errorf("deleting floor: %w", err)
	}

	return done("delete floor").
		with("floor_id", entry.FloorID).
		with("name", entry.Name).
		text("deleted floor %q", entry.FloorID).
		render(w)
}
