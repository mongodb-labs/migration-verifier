package partitions

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mongodb-labs/migration-tools/option"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"
)

func TestFindGreatestObjectID(t *testing.T) {
	connStr := os.Getenv("MVTEST_SRC")
	if connStr == "" {
		t.Skip("No MVTEST_SRC found; skipping.")
	}

	ctx := t.Context()

	client, err := mongo.Connect(options.Client().ApplyURI(connStr))
	require.NoError(t, err)
	// t.Context() is canceled before cleanups run.
	cleanupCtx := context.WithoutCancel(ctx)
	t.Cleanup(func() { _ = client.Disconnect(cleanupCtx) })

	db := client.Database(
		strings.ReplaceAll(t.Name(), "/", "_"),
		options.Database().SetWriteConcern(writeconcern.Majority()),
	)
	require.NoError(t, db.Drop(ctx))
	t.Cleanup(func() { _ = db.Drop(cleanupCtx) })

	logger := newLogger()

	t.Run("nonexistent collection", func(t *testing.T) {
		found, err := FindGreatestObjectID(ctx, logger, db.Collection("nonexistent"))
		require.NoError(t, err)
		assert.Equal(t, option.None[bson.ObjectID](), found)
	})

	t.Run("no ObjectIDs", func(t *testing.T) {
		coll := db.Collection("noObjectIDs")

		_, err := coll.InsertMany(
			ctx,
			[]any{
				bson.D{{"_id", 1}},
				bson.D{{"_id", "str"}},
				bson.D{{"_id", bson.NewDateTimeFromTime(time.Now())}},
			},
		)
		require.NoError(t, err)

		found, err := FindGreatestObjectID(ctx, logger, coll)
		require.NoError(t, err)
		assert.Equal(t, option.None[bson.ObjectID](), found)
	})

	t.Run("mixed _id types", func(t *testing.T) {
		coll := db.Collection("mixed")

		oids := lo.Map(
			[]int64{1_000, 2_000_000_000, 5, 1_500_000_000},
			func(secs int64, _ int) bson.ObjectID {
				return bson.NewObjectIDFromTimestamp(time.Unix(secs, 0))
			},
		)

		expected := lo.MaxBy(
			oids,
			func(a, b bson.ObjectID) bool { return bytes.Compare(a[:], b[:]) > 0 },
		)

		// The non-ObjectID _ids sort both before and after ObjectIDs.
		docs := []any{
			bson.D{{"_id", 1}},
			bson.D{{"_id", "str"}},
			bson.D{{"_id", bson.D{{"a", 1}}}},
			bson.D{{"_id", true}},
			bson.D{{"_id", bson.NewDateTimeFromTime(time.Now())}},
			bson.D{{"_id", bson.Timestamp{T: 1, I: 1}}},
		}

		for _, oid := range oids {
			docs = append(docs, bson.D{{"_id", oid}})
		}

		_, err := coll.InsertMany(ctx, docs)
		require.NoError(t, err)

		// The query may read from a secondary that hasn’t caught up yet.
		assert.EventuallyWithT(
			t,
			func(c *assert.CollectT) {
				found, err := FindGreatestObjectID(ctx, logger, coll)
				require.NoError(c, err)
				assert.Equal(c, option.Some(expected), found)
			},
			time.Minute,
			10*time.Millisecond,
		)
	})
}
