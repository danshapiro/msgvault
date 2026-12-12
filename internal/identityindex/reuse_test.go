package identityindex

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRefreshRelationshipActivity(t *testing.T) {
	for _, scenario := range []string{
		"unchanged", "cutoff advances", "cutoff retreats", "attendee removed", "unsent",
		"move year", "delete year", "roster", "canonical", "owner", "cross-year chat",
		"same-day edits", "directory edit",
	} {
		t.Run(scenario, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			committed, db := writeRelationshipBaseFixture(t, false)
			staged, _ := writeRelationshipBaseFixture(t, false)
			before := time.Date(2026, 7, 20, 9, 0, 0, 0, time.UTC)
			after := before
			switch scenario {
			case "cutoff advances":
				after = before.Add(2 * time.Hour)
			case "cutoff retreats":
				before = after.Add(2 * time.Hour)
			default:
				before = before.AddDate(2, 0, 0)
				after = before
			}
			for _, root := range []string{committed, staged} {
				if scenario == "cross-year chat" {
					setChatRelationshipFixture(t, db, root, 100, 2026)
				} else if scenario != "attendee removed" {
					// A received email from the non-owner contributes to temperature.
					rewriteRelationshipBase(t, db, root, "messages", "SELECT * REPLACE (2::BIGINT AS sender_id) FROM src")
				}
				addRelationshipHistory(t, db, root)
				if scenario == "same-day edits" {
					rewriteRelationshipBase(t, db, root, "messages", `SELECT * FROM src
						UNION ALL SELECT * EXCLUDE(n) REPLACE (n AS id, sent_at + INTERVAL '1 hour' AS sent_at)
						FROM src, range(101,103) r(n) WHERE id=100`)
					rewriteRelationshipBase(t, db, root, "message_recipients", `SELECT * FROM src
						UNION ALL SELECT * EXCLUDE(n) REPLACE (n AS message_id) FROM src, range(101,103) r(n) WHERE message_id=100`)
				}
			}
			_, err := Build(t.Context(), db, BuildOptions{StagedBaseRoot: committed, OutputRoot: committed, EffectiveAt: before})
			require.NoError(err)
			opts := BuildOptions{CommittedRoot: committed, StagedBaseRoot: staged, OutputRoot: staged, EffectiveAt: after, ReuseUnchanged: true}
			switch scenario {
			case "same-day edits":
				rewriteRelationshipBase(t, db, staged, "messages", "SELECT * REPLACE (IF(id=101,4,sender_id) AS sender_id) FROM src WHERE id<>100")
				rewriteRelationshipBase(t, db, staged, "message_recipients", "SELECT * FROM src WHERE message_id<>100 AND NOT (message_id=101 AND recipient_type='cc')")
			case "directory edit":
				replaceRelationshipParquet(t, db, staged, "participant_identifiers", `SELECT 2::BIGINT AS participant_id,
					'email' AS identifier_type, 'new@example.org' AS identifier_value, 'New Name' AS display_value, true AS is_primary`)
				rewriteRelationshipBase(t, db, staged, "participants", "SELECT * REPLACE ('' AS display_name) FROM src")
			case "attendee removed":
				rewriteRelationshipBase(t, db, staged, "message_recipients", "SELECT * FROM src WHERE message_id <> 100 OR participant_id <> 2")
			case "unsent":
				opts.UnsentMessages = "(SELECT 100::BIGINT AS message_id)"
			case "move year":
				rewriteRelationshipBase(t, db, staged, "messages", "SELECT * REPLACE (IF(id=100, TIMESTAMP '2027-06-03', sent_at) AS sent_at) FROM src")
			case "delete year", "cross-year chat":
				rewriteRelationshipBase(t, db, staged, "messages", "SELECT * FROM src WHERE id <> 100")
			case "roster":
				replaceRelationshipParquet(t, db, staged, "conversation_participants", "SELECT 10::BIGINT AS conversation_id, 3::BIGINT AS participant_id")
			case "canonical":
				replaceRelationshipParquet(t, db, staged, "participant_clusters", "SELECT 4::BIGINT AS participant_id, 2::BIGINT AS canonical_id")
			case "owner":
				replaceRelationshipParquet(t, db, staged, "owner_participants", "SELECT 1::BIGINT AS source_id, 2::BIGINT AS participant_id")
			}
			progress := map[string]bool{}
			opts.Progress = func(dataset string, _ time.Duration) { progress[dataset] = true }
			actual, err := Build(t.Context(), db, opts)
			require.NoError(err)
			if scenario != "owner" && scenario != "roster" && scenario != "canonical" {
				assertSharedShards(t, committed, staged, filepath.Join(DatasetActivity, "occurred_year=2025"))
				assert.False(progress["relationship_activity_edges"], "reduced the entire archive")
			}
			if scenario == "cutoff advances" || scenario == "cutoff retreats" {
				assert.NotEqual(relationshipParquetCount(t, db, committed, DatasetTemperatureContributions),
					relationshipParquetCount(t, db, staged, DatasetTemperatureContributions))
			}
			if scenario == "unchanged" || scenario == "directory edit" || scenario == "cutoff advances" || scenario == "cutoff retreats" {
				for _, dataset := range []string{DatasetLogicalContributions, DatasetDomains, DatasetRelationshipDaily} {
					assertSharedShards(t, committed, staged, dataset)
				}
				if scenario == "unchanged" {
					assertSharedShards(t, committed, staged, DatasetTemperatureContributions)
				}
			}
			opts.ReuseUnchanged = false
			opts.OutputRoot = t.TempDir()
			expected, err := Build(t.Context(), db, opts)
			require.NoError(err)
			assert.Equal(expected.Stats, actual.Stats)
			assert.Equal(expected.ConversationParticipantsFingerprint, actual.ConversationParticipantsFingerprint)
			for _, dataset := range RequiredDatasets {
				current := readParquetRelation([]string{parquetDatasetGlob(staged, dataset)}, dataset == DatasetActivity)
				reference := readParquetRelation([]string{parquetDatasetGlob(opts.OutputRoot, dataset)}, dataset == DatasetActivity)
				var differences int64
				err := db.QueryRowContext(t.Context(), fmt.Sprintf(`SELECT count(*) FROM (
					(SELECT * FROM %[1]s EXCEPT ALL SELECT * FROM %[2]s)
					UNION ALL (SELECT * FROM %[2]s EXCEPT ALL SELECT * FROM %[1]s))`, current, reference)).Scan(&differences)
				require.NoError(err)
				assert.Zero(differences, dataset)
			}
		})
	}
}

func rewriteRelationshipBase(t *testing.T, db *sql.DB, root, dataset, query string) {
	t.Helper()
	old := moveRelationshipDatasetAside(t, root, dataset)
	replaceRelationshipParquet(t, db, root, dataset, "WITH src AS (SELECT * FROM read_parquet('"+quoteSQLString(parquetDatasetGlob(old, dataset))+"')) "+query)
}

func addRelationshipHistory(t *testing.T, db *sql.DB, root string) {
	t.Helper()
	rewriteRelationshipBase(t, db, root, "messages", `SELECT * FROM src
		UNION ALL SELECT * REPLACE (99::BIGINT AS id, TIMESTAMP '2025-03-01' AS sent_at, 2025 AS year) FROM src`)
	rewriteRelationshipBase(t, db, root, "message_recipients", `SELECT * FROM src
		UNION ALL SELECT * REPLACE (99::BIGINT AS message_id) FROM src`)
}

func assertSharedShards(t *testing.T, committed, staged, dataset string) {
	t.Helper()
	shards, err := filepath.Glob(filepath.Join(committed, dataset, "*.parquet"))
	require.NoError(t, err)
	require.NotEmpty(t, shards)
	for _, path := range shards {
		old, err := os.Stat(path)
		require.NoError(t, err)
		fresh, err := os.Stat(filepath.Join(staged, dataset, filepath.Base(path)))
		require.NoError(t, err)
		assert.True(t, os.SameFile(old, fresh), dataset)
	}
}
