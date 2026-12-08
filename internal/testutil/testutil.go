package testutil

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log"
	mrand "math/rand/v2"
	"testing"

	"github.com/10gen/migration-verifier/internal/util"
	"github.com/pkg/errors"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readconcern"
)

func generateRandomFieldName(baseName string) string {
	b := make([]byte, 4) // 8 hex chars
	_, err := rand.Read(b)
	if err != nil {
		log.Fatal(err)
	}
	return baseName + "_" + hex.EncodeToString(b)
}

// Returns an agg pipeline that sorts results according to a static list
// of values. Any result that doesn’t match a list value goes at the end.
func SortByListAgg[T any](
	fieldName string,
	values []T,
) []bson.D {
	fieldRef := "$" + fieldName

	sortField := generateRandomFieldName("sortOrder")

	branches := lo.Map(
		values,
		func(v T, i int) bson.D {
			return bson.D{
				{"case", bson.D{{"$eq", bson.A{
					fieldRef,
					bson.D{{"$literal", v}},
				}}}},
				{"then", i},
			}
		},
	)

	return mongo.Pipeline{
		{{"$addFields", bson.D{
			{sortField, bson.D{{"$switch", bson.D{
				{"branches", branches},
				{"default", len(values)},
			}}}},
		}}},
		{{"$sort", bson.D{{sortField, 1}}}},
		{{"$project", bson.D{{sortField, 0}}}},
	}
}

// Marshal wraps `bsonMarshal` with a panic on failure.
func MustMarshal(doc any) bson.Raw {
	raw, err := bson.Marshal(doc)
	if err != nil {
		panic("bson.Marshal (error in test): " + err.Error())
	}

	return raw
}

// DocsToCursor returns an in-memory cursor created from the given
// documents with a panic on failure.
func DocsToCursor(docs []bson.D) *mongo.Cursor {
	cursor, err := mongo.NewCursorFromDocuments(convertDocsToAnys(docs), nil, nil)
	if err != nil {
		panic("NewCursorFromDocuments (error in test): " + err.Error())
	}

	return cursor
}

func convertDocsToAnys(docs []bson.D) []any {
	anys := make([]any, len(docs))
	for i, doc := range docs {
		anys[i] = doc
	}

	return anys
}

func KillTransactions(
	ctx context.Context,
	t *testing.T,
	client *mongo.Client,
) {
	cursor, err := client.Database(
		"admin",
		options.Database().SetReadConcern(readconcern.Local()),
	).Aggregate(
		ctx,
		mongo.Pipeline{
			{{"$currentOp", bson.D{}}},
			{{"$match", bson.D{
				// NB: We might think to check that t.p.txnNumber exists. We
				// don’t do that, though, because normal retryable writes also
				// contain a txnNumber. If we killed all ops with a txnNumber,
				// then, we’d kill those normal writes.
				//
				// The below is what actually distingues “real”
				// (i.e., multi-document) transactions from normal writes.
				{"transaction.parameters.autocommit", false},
			}}},
		},
	)
	require.NoError(t, err)

	type txn struct {
		LSID struct {
			ID bson.Binary
		}
	}

	var txns []txn
	require.NoError(t, cursor.All(ctx, &txns))

	if len(txns) == 0 {
		return
	}

	t.Logf("Killing %d transaction(s) via killSessions …", len(txns))

	sessionsToKill := lo.Map(
		txns,
		func(t txn, _ int) bson.D {
			return bson.D{{"id", t.LSID.ID}}
		},
	)

	require.NoError(
		t,
		client.Database("admin").RunCommand(
			ctx,
			bson.D{
				{"killSessions", sessionsToKill},
			},
		).Err(),
	)
}

func KillApplicationChangeStreams(
	ctx context.Context,
	t *testing.T,
	client *mongo.Client,
	versionArray []int,
	appName string,
) error {
	currentOpArg := bson.D{}

	if util.ClusterHasCurrentOpIdleCursors([2]int(versionArray)) {
		currentOpArg = append(
			currentOpArg,
			bson.E{"idleCursors", true},
		)
	}

	// Kill verifier’s change stream.
	cursor, err := client.Database(
		"admin",
		options.Database().SetReadConcern(readconcern.Local()),
	).Aggregate(
		ctx,
		mongo.Pipeline{
			{
				{"$currentOp", currentOpArg},
			},
			{
				{"$match", bson.D{
					{"clientMetadata.application.name", appName},
					{"command.collection", "$cmd.aggregate"},
					{
						"cursor.originatingCommand.pipeline.0.$_internalChangeStreamOplogMatch",
						bson.D{{"$type", "object"}},
					},
				}},
			},
		},
	)
	if err != nil {
		return errors.Wrapf(err, "failed to list %#q's change streams", appName)
	}

	ops := []struct {
		Opid any
	}{}
	err = cursor.All(ctx, &ops)
	if err != nil {
		return errors.Wrapf(err, "failed to decode %#q's change streams", appName)
	}

	for _, op := range ops {
		t.Logf("Killing change stream op %+v", op.Opid)

		err := client.Database("admin").RunCommand(
			ctx,
			bson.D{
				{"killOp", 1},
				{"op", op.Opid},
			},
		).Err()
		if err != nil {
			return errors.Wrapf(err, "failed to kill change stream with opId %#q", op.Opid)
		}
	}

	return nil
}

const charset = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

func RandomString(n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = charset[mrand.IntN(len(charset))]
	}
	return string(b)
}
