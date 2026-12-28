//go:build integration

package index

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gupta-akshay/postgres-mcp/internal/db"
)

// pg_stat_statements stores "user_id = $1", not the constant, so workload advice
// depends on planning placeholders. The size check fails on the 1 MB fallback.
func TestAnalyzeQueries_Placeholder_Integration(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping integration test")
	}
	// Other packages list the tables in public while this runs, so stay out of it.
	schema := fmt.Sprintf("dta_%d", time.Now().UnixNano())
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	d, err := db.New(ctx, dsn+sep+"search_path="+schema+",public", false)
	require.NoError(t, err)
	t.Cleanup(d.Close)
	if err := db.RequireExtension(ctx, d, "hypopg"); err != nil {
		t.Skip(err)
	}

	require.NoError(t, d.Execute(ctx, "CREATE SCHEMA "+schema))
	t.Cleanup(func() { _ = d.Execute(ctx, "DROP SCHEMA "+schema+" CASCADE") })
	for _, sql := range []string{
		"CREATE TABLE big AS SELECT s AS id, s % 5000 AS user_id FROM generate_series(1, 200000) s",
		"CREATE TABLE tiny AS SELECT 1 AS note_id",
		"ANALYZE big",
	} {
		require.NoError(t, d.Execute(ctx, sql))
	}

	queries := []string{
		"SELECT * FROM big WHERE user_id = $1",
		// no index helps these, so the best one saves only a third in total
		"SELECT sum(id) FROM big",
		"SELECT sum(user_id) FROM big",
		// an index here is tiny and useless, and must not win on size
		"SELECT * FROM tiny WHERE note_id = $1",
		"SELECT * FROM pg_class WHERE relname = $1",
		"CREATE TABLE nope (id int)",
	}
	result, err := AnalyzeQueries(ctx, d, queries, DefaultDTAConfig())
	require.NoError(t, err)
	assert.Equal(t, 1, result.Summary.SkippedQueries)
	require.Len(t, result.Recommendations, 1)
	assert.Equal(t, []string{"user_id"}, result.Recommendations[0].Index.Columns)
	assert.Greater(t, result.Recommendations[0].EstimatedSizeMB, 2.0)
	assert.Greater(t, result.Summary.ImprovementFactor, 1.3)
}
