package explain

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/gupta-akshay/postgres-mcp/internal/db"
)

// HypotheticalIndex is a CREATE INDEX statement to simulate via HypoPG.
type HypotheticalIndex struct {
	Definition string `json:"definition"` // e.g. "CREATE INDEX ON orders (status)"
}

// PlanResult holds the output of an EXPLAIN (ANALYZE) call.
type PlanResult struct {
	Plan         any     `json:"plan"`
	PlanningTime float64 `json:"planning_time_ms,omitempty"`
	ExecTime     float64 `json:"execution_time_ms,omitempty"`
	TotalCost    float64 `json:"total_cost"`
}

// ExplainResult is the full response for the explain_query tool.
type ExplainResult struct {
	Query       string      `json:"query"`
	BasePlan    *PlanResult `json:"base_plan"`
	HypoPlan    *PlanResult `json:"hypo_plan,omitempty"`
	Improvement float64     `json:"improvement_factor,omitempty"`
	Indexes     []string    `json:"simulated_indexes,omitempty"`
}

// ExplainQuery runs EXPLAIN [ANALYZE] on query. When hypotheticalIndexes is
// provided it also runs EXPLAIN with those indexes simulated via HypoPG and
// returns a before/after comparison.
func ExplainQuery(
	ctx context.Context,
	d db.Querier,
	query string,
	analyze bool,
	hypotheticalIndexes []HypotheticalIndex,
) (*ExplainResult, error) {
	basePlan, err := runExplain(ctx, d, query, analyze)
	if err != nil {
		return nil, fmt.Errorf("explain query: %w", err)
	}

	result := &ExplainResult{
		Query:    query,
		BasePlan: basePlan,
	}

	if len(hypotheticalIndexes) == 0 {
		return result, nil
	}

	// Verify HypoPG is available
	if err := db.RequireExtension(ctx, d, "hypopg"); err != nil {
		return nil, err
	}

	defs := make([]string, len(hypotheticalIndexes))
	for i, h := range hypotheticalIndexes {
		defs[i] = h.Definition
	}

	hypoPlan, err := withHypotheticalIndexes(ctx, d, defs, func(q db.Querier) (*PlanResult, error) {
		return runExplain(ctx, q, query, false)
	})
	if err != nil {
		return nil, fmt.Errorf("explain with hypothetical indexes: %w", err)
	}

	result.HypoPlan = hypoPlan
	result.Indexes = defs
	if basePlan.TotalCost > 0 {
		result.Improvement = basePlan.TotalCost / max(hypoPlan.TotalCost, 0.001)
	}
	return result, nil
}

// GetPlan returns the estimated plan for query without executing it.
func GetPlan(ctx context.Context, d db.Querier, query string) (*PlanResult, error) {
	return runExplain(ctx, d, query, false)
}

// GetQueryCost returns the planner's estimated total cost for query (using
// hypothetical indexes if provided). Used internally by the DTA algorithm.
func GetQueryCost(ctx context.Context, d db.Querier, query string) (float64, error) {
	plan, err := GetPlan(ctx, d, query)
	if err != nil {
		return 0, err
	}
	return plan.TotalCost, nil
}

// GetQueryCostWithIndexes returns the estimated cost after simulating indexes.
func GetQueryCostWithIndexes(ctx context.Context, d db.Querier, query string, indexDefs []string) (float64, error) {
	var cost float64
	var planErr error

	_, err := withHypotheticalIndexes(ctx, d, indexDefs, func(q db.Querier) (*PlanResult, error) {
		plan, err := runExplain(ctx, q, query, false)
		if plan != nil {
			cost = plan.TotalCost
		}
		planErr = err
		return plan, err
	})
	if err != nil {
		return 0, err
	}
	return cost, planErr
}

// ─── internal helpers ────────────────────────────────────────────────────────

// paramPattern finds the $1 placeholders that pg_stat_statements puts in place
// of constants. A plain EXPLAIN rejects them.
var paramPattern = regexp.MustCompile(`\$\d`)

// explainGeneric plans a query whose parameter values are unknown.
// EXPLAIN (GENERIC_PLAN) needs PostgreSQL 16, and pgx insists on binding values
// to it; the planner then folds those NULLs into a plan that reads no rows.
func explainGeneric(ctx context.Context, d db.Querier, opts, query string) (rows []map[string]any, err error) {
	err = d.WithConn(ctx, func(ctx context.Context, q db.Querier) error {
		if _, err := q.InternalQuery(ctx, "PREPARE postgres_mcp_plan AS "+query); err != nil {
			return err
		}
		// The connection returns to the pool, so clean up even after a timeout.
		cleanup := context.WithoutCancel(ctx)
		defer q.InternalQuery(cleanup, "DEALLOCATE postgres_mcp_plan") //nolint:errcheck
		defer q.InternalQuery(cleanup, "RESET plan_cache_mode")        //nolint:errcheck
		if _, err := q.InternalQuery(ctx, "SET plan_cache_mode = force_generic_plan"); err != nil {
			return err
		}
		params, err := q.InternalQuery(ctx, `SELECT '(' || string_agg('NULL', ', ') || ')' AS args
			FROM pg_prepared_statements, unnest(parameter_types) WHERE name = 'postgres_mcp_plan'`)
		if err != nil {
			return err
		}
		args := ""
		if len(params) > 0 && params[0]["args"] != nil {
			args = db.ToString(params[0]["args"])
		}
		rows, err = q.InternalQuery(ctx, fmt.Sprintf("EXPLAIN (%s) EXECUTE postgres_mcp_plan%s", opts, args))
		return err
	})
	return rows, err
}

func runExplain(ctx context.Context, d db.Querier, query string, analyze bool) (*PlanResult, error) {
	// EXPLAIN ANALYZE actually executes the query; block it in restricted mode to
	// prevent write side-effects from slipping through via EXPLAIN.
	if analyze && d.IsRestricted() {
		return nil, fmt.Errorf("EXPLAIN ANALYZE is not permitted in restricted mode")
	}

	opts := []string{"FORMAT JSON", "COSTS true"}
	if analyze {
		opts = append(opts, "ANALYZE true", "BUFFERS true")
	}

	var rows []map[string]any
	var err error
	if !analyze && paramPattern.MatchString(query) {
		rows, err = explainGeneric(ctx, d, strings.Join(opts, ", "), query)
	} else {
		rows, err = d.InternalQuery(ctx, fmt.Sprintf("EXPLAIN (%s) %s", strings.Join(opts, ", "), query))
	}
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("EXPLAIN returned no output")
	}

	// pgx returns the JSON column as a string (text type from PostgreSQL)
	raw := db.ToString(rows[0]["QUERY PLAN"])
	if raw == "" {
		// try lowercase key
		raw = db.ToString(rows[0]["query plan"])
	}

	// EXPLAIN (FORMAT JSON) returns a JSON array: [{Plan:{...}, Planning Time:..., ...}]
	var plans []map[string]any
	if err := json.Unmarshal([]byte(raw), &plans); err != nil {
		return nil, fmt.Errorf("parse explain JSON: %w", err)
	}
	if len(plans) == 0 {
		return nil, fmt.Errorf("empty EXPLAIN output")
	}

	top := plans[0]
	planNode := top["Plan"]

	result := &PlanResult{Plan: planNode}

	if pt, ok := top["Planning Time"].(float64); ok {
		result.PlanningTime = pt
	}
	if et, ok := top["Execution Time"].(float64); ok {
		result.ExecTime = et
	}

	// Extract total cost from top-level plan node
	if planMap, ok := planNode.(map[string]any); ok {
		if tc, ok := planMap["Total Cost"].(float64); ok {
			result.TotalCost = tc
		}
	}

	return result, nil
}

// withHypotheticalIndexes pins all HypoPG operations (create, explain, reset)
// to a single connection so that session-local hypothetical indexes are visible
// to the EXPLAIN call. fn receives the pinned Querier and must use it for all
// database access within the callback.
func withHypotheticalIndexes(ctx context.Context, d db.Querier, defs []string, fn func(db.Querier) (*PlanResult, error)) (*PlanResult, error) {
	var result *PlanResult
	err := d.WithConn(ctx, func(ctx context.Context, q db.Querier) error {
		for _, def := range defs {
			_, createErr := q.InternalQuery(ctx, fmt.Sprintf("SELECT hypopg_create_index('%s')", escapeSingleQuotes(def)))
			if createErr != nil {
				q.InternalQuery(ctx, "SELECT hypopg_reset()") //nolint:errcheck
				return fmt.Errorf("create hypothetical index %q: %w", def, createErr)
			}
		}

		var fnErr error
		result, fnErr = fn(q)

		// Always reset, even on error
		q.InternalQuery(ctx, "SELECT hypopg_reset()") //nolint:errcheck
		return fnErr
	})
	return result, err
}

func escapeSingleQuotes(s string) string {
	return strings.ReplaceAll(s, "'", "''")
}

func max(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}
