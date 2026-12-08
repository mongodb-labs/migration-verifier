package partitions

import (
	"context"

	"github.com/10gen/migration-verifier/internal/logger"
	"github.com/10gen/migration-verifier/internal/retry"
	"github.com/mongodb-labs/migration-tools/bsontools"
	"github.com/mongodb-labs/migration-tools/option"
	"github.com/pkg/errors"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// FindGreatestObjectID returns the collection’s greatest ObjectID _id, via
// the _id index. It returns None if the collection has no ObjectID _ids.
//
// Like partitioning queries, this may read from a secondary.
func FindGreatestObjectID(
	ctx context.Context,
	logger *logger.Logger,
	coll *mongo.Collection,
) (option.Option[bson.ObjectID], error) {
	var result option.Option[bson.ObjectID]

	err := retry.New().WithCallback(
		func(ctx context.Context, _ *retry.FuncInfo) error {
			raw, err := ForPartitionAggregation(coll).FindOne(
				ctx,
				bson.D{{"_id", bson.D{
					{"$type", "objectId"},
				}}},
				options.FindOne().
					SetSort(bson.D{{"_id", -1}}).
					SetProjection(bson.D{{"_id", 1}}).
					SetHint(bson.D{{"_id", 1}}),
			).Raw()
			if errors.Is(err, mongo.ErrNoDocuments) {
				result = option.None[bson.ObjectID]()
				return nil
			}
			if err != nil {
				return err
			}

			oid, err := bsontools.RawLookup[bson.ObjectID](raw, "_id")
			if err != nil {
				return err
			}

			result = option.Some(oid)

			return nil
		},
		"seeking greatest ObjectID _id in %#q",
		coll.Database().Name()+"."+coll.Name(),
	).Run(ctx, logger)

	return result, err
}
