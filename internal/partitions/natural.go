package partitions

import (
	"context"
	"fmt"
	"strings"

	"github.com/10gen/migration-verifier/chanutil"
	"github.com/10gen/migration-verifier/internal/logger"
	"github.com/10gen/migration-verifier/internal/types"
	"github.com/10gen/migration-verifier/internal/util"
	"github.com/10gen/migration-verifier/mmongo"
	"github.com/10gen/migration-verifier/mmongo/cursor"
	"github.com/10gen/migration-verifier/timeseries"
	"github.com/mongodb-labs/migration-tools/bsontools"
	"github.com/mongodb-labs/migration-tools/option"
	"github.com/pkg/errors"
	"github.com/samber/lo"
	"github.com/samber/mo"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readconcern"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
)

const (
	// RecordID is the server’s name for record IDs in responses.
	RecordID = "$recordId"
)

// CreateSingleNaturalOrderPartition returns a natural-order “partition” that
// includes the entire collection (stopping at the top record ID). This is
// needed when the source cluster cannot partition a natural scan.
//
// This returns empty if the collection is empty, which means generation 0
// should skip this collection.
func CreateSingleNaturalOrderPartition(
	ctx context.Context,
	srcColl *mongo.Collection,
	subLogger *logger.Logger,
	srcURI string,
	readPref *readpref.ReadPref,
	afterClusterTime bson.Timestamp,
) (option.Option[Partition], error) {
	directColl, hostnameAndPort, topIDOpt, err := getDirectCollAndTopID(
		ctx,
		srcColl,
		subLogger,
		srcURI,
		readPref,
		afterClusterTime,
	)
	if err != nil {
		return option.None[Partition](), err
	}

	defer mmongo.DisconnectOrWarn(ctx, subLogger, directColl.Database().Client())

	if !topIDOpt.IsSome() {
		return option.None[Partition](), nil
	}

	return option.Some(Partition{
		Natural:         true,
		HostnameAndPort: option.Some(hostnameAndPort),
		Ns: &Namespace{
			srcColl.Database().Name(),
			srcColl.Name(),
		},
		Key: PartitionKey{
			Lower: bsontools.ToRawValue(bson.Null{}),
		},
		Upper: topIDOpt.MustGet(),
	}), nil
}

// getDirectCollAndTopID returns a collection handle from a new direct client
// to the node that the given readPref selects.
//
// If this succeeds, the caller MUST disconnect the returned collection’s
// client.
func getDirectCollAndTopID(
	ctx context.Context,
	srcColl *mongo.Collection,
	subLogger *logger.Logger,
	srcURI string,
	readPref *readpref.ReadPref,
	afterClusterTime bson.Timestamp,
) (*mongo.Collection, string, option.Option[bson.RawValue], error) {
	helloRaw, err := util.GetHelloRaw(
		ctx,
		srcColl.Database().Client(),
		option.Some(readPref),
	)
	if err != nil {
		return nil, "", option.None[bson.RawValue](), errors.Wrapf(err, "sending hello/isMaster")
	}

	hostnameAndPort, err := bsontools.RawLookup[string](helloRaw, "me")
	if err != nil {
		return nil, "", option.None[bson.RawValue](), errors.Wrapf(err, "parsing server’s hostname/port from response")
	}

	directClient, err := mmongo.GetDirectClient(srcURI, hostnameAndPort)
	if err != nil {
		return nil, "", option.None[bson.RawValue](), errors.Wrapf(err, "connecting for natural partition")
	}

	coll := directClient.
		Database(srcColl.Database().Name()).
		Collection(srcColl.Name())

		// Avoid storing a null upper limit. See architecture
	// documentation for rationale.
	topRecordIDOpt, err := GetTopRecordID(ctx, coll, afterClusterTime)
	if err != nil {
		mmongo.DisconnectOrWarn(ctx, subLogger, directClient)

		return nil, "", option.None[bson.RawValue](), errors.Wrapf(err, "fetching top record ID")
	}

	var recIDOpt option.Option[bson.RawValue]
	if recID, hasRecID := topRecordIDOpt.Get(); hasRecID {
		recIDOpt = option.Some(recID)
	}

	return coll, hostnameAndPort, recIDOpt, nil
}

// PartitionCollectionNaturalOrder spawns a goroutine that partitions the
// collection in natural order.
//
// Callers should parse the Partition structs from the returned channel.
// Each Partition gets a dedicated task. The channel is closed once all
// partitions are sent. If the collection is empty, the returned channel
// is already closed.
//
// NB: This ignores document filtering because we’re doing a collection
// scan anyway later on to compare the documents.
func PartitionCollectionNaturalOrder(
	ctx context.Context,
	baseColl *mongo.Collection,
	idealPartitionBytes types.ByteCount,
	subLogger *logger.Logger,
	srcURI string,
	readPref *readpref.ReadPref,
	afterClusterTime bson.Timestamp,
) (chan mo.Result[Partition], error) {

	// Time-series bucket collections’ `_id`s are always auto-assigned, which
	// means we might as well always partition them by ID.
	lo.Assertf(
		!strings.HasPrefix(baseColl.Name(), timeseries.BucketPrefix),
		"timeseries buckets (%s) must be ID-partitioned",
		baseColl.Name(),
	)

	coll, hostnameAndPort, topRecordIDOpt, err := getDirectCollAndTopID(
		ctx,
		baseColl,
		subLogger,
		srcURI,
		readPref,
		afterClusterTime,
	)
	if err != nil {
		return nil, err
	}

	// Once partitioning starts, the partitioning goroutine owns the direct
	// client (and the session, below).
	startedPartitioning := false
	defer func() {
		if !startedPartitioning {
			mmongo.DisconnectOrWarn(ctx, subLogger, coll.Database().Client())
		}
	}()

	pChan := make(chan mo.Result[Partition])

	topRecordID, hasDocs := topRecordIDOpt.Get()
	if !hasDocs {
		// If the collection is empty then there’s no point in partitioning it.
		// Any documents created during generation 0 will be rechecked in
		// generation 1.
		//
		// The caller decided to partition this collection based on its
		// stats, which can disagree with what we just read (e.g., if
		// documents were deleted in the interim, or if fast-count is
		// inaccurate). So we return a closed channel rather than nil:
		// reading from a nil channel would block forever.
		close(pChan)
		return pChan, nil
	}

	collSizeInBytes, docCount, err := GetSizeAndDocumentCount(ctx, subLogger, coll)
	if err != nil {
		return nil, errors.Wrapf(err, "getting collection size & count")
	}

	idealNumPartitions := util.DivideToF64(collSizeInBytes, idealPartitionBytes)

	// Use min() to prevent docCount==0 or some other silliness from
	// causing a failure.
	sampleRate := min(1, util.DivideToF64(idealNumPartitions, docCount))

	cmd := bson.D{
		{"find", coll.Name()},
		{"hint", bson.D{{"$natural", 1}}},

		// We fetch partition boundaries one at a time.
		{"batchSize", 1},
		{"filter", bson.D{{"$sampleRate", sampleRate}}},
		{"$_requestResumeToken", true},
		{"readConcern", bson.D{
			{"level", "majority"},
			{"afterClusterTime", afterClusterTime},
		}},

		// Discard the actual document. All we want are the resume tokens.
		{"projection", bson.D{
			{"_id", 0},

			// This is here to make the server suppress the other fields, too.
			// (Without this, we’ll still get full documents sans _id.)
			{"_", bson.D{{"$literal", true}}},
		}},

		{"comment", "partition"},
	}

	sess, err := coll.Database().Client().StartSession()
	if err != nil {
		return nil, errors.Wrapf(err, "starting session")
	}

	defer func() {
		if !startedPartitioning {
			sess.EndSession(ctx)
		}
	}()

	sessCtx := mongo.NewSessionContext(ctx, sess)

	// No readpref is necessary because this should be a direct connection.
	resp := coll.Database().RunCommand(sessCtx, cmd)

	c, err := cursor.New(coll.Database(), resp, sess)
	if err != nil {
		return nil, errors.Wrapf(err, "opening partition query (%+v)", cmd)
	}

	curTokenOpt, err := cursor.GetResumeToken(c)
	if err != nil {
		return nil, errors.Wrapf(err, "extracting resume token")
	}

	// Confirm that we can, in fact, partition this collection naturally:
	if curToken, hasToken := curTokenOpt.Get(); hasToken {
		recIDRV, err := curToken.LookupErr(RecordID)
		if err != nil {
			return nil, errors.Wrapf(err, "extracting record ID from resume token (%v)", curToken)
		}

		if !bsontools.GetComparableTypes().Contains(recIDRV.Type) {
			// This likely indicates a new, unexpected collection type.
			return nil, fmt.Errorf("uncomparable BSON type (%s) for record ID (%s)", recIDRV.Type, recIDRV)
		}
	}

	startedPartitioning = true

	go func() {
		defer func() {
			close(pChan)
			sess.EndSession(ctx)
			mmongo.DisconnectOrWarn(ctx, subLogger, coll.Database().Client())
		}()

		priorToken := bsontools.ToRawValue(bson.Null{})
		var err error

		for {
			var curTokenOpt option.Option[bson.Raw]
			curTokenOpt, err = cursor.GetResumeToken(c)
			if err != nil {
				err = errors.Wrapf(err, "reading resume token from server response")
				break
			}

			var recIDRV bson.RawValue

			curToken, hasToken := curTokenOpt.Get()
			if hasToken {
				recIDRV, err = curToken.LookupErr(RecordID)
				if err != nil {
					err = errors.Wrapf(err, "reading record ID from resume token (%v)", curToken)
					break
				}
			} else {
				if !c.IsFinished() {
					err = errors.New("server omitted resume token from unfinished cursor’s response?!?!")
					break
				}

				recIDRV = topRecordID
			}

			// This can happen at the end of a cursor.
			if recIDRV.Type == bson.TypeNull {
				recIDRV = topRecordID
			}

			partition := Partition{
				Natural:         true,
				HostnameAndPort: option.Some(hostnameAndPort),
				Ns:              &Namespace{coll.Database().Name(), coll.Name()},
				Key: PartitionKey{
					Lower: priorToken,
				},
				Upper: recIDRV,
			}

			err = chanutil.WriteWithDoneCheck(
				ctx,
				pChan,
				mo.Ok(partition),
			)

			if err != nil && !errors.Is(err, context.Canceled) {
				subLogger.Warn().
					Err(err).
					Any("partition", partition).
					Msg("Failed to report new partition.")

				return
			}

			if c.IsFinished() {
				break
			}

			priorToken = bsontools.ToRawValue(curToken)

			err = c.GetNext(ctx, bson.E{"batchSize", 1})
			if err != nil {
				err = errors.Wrapf(err, "fetching next partition bound")
				break
			}
		}

		if err != nil {
			err := chanutil.WriteWithDoneCheck(
				ctx,
				pChan,
				mo.Err[Partition](err),
			)

			if err != nil && !errors.Is(err, context.Canceled) {
				subLogger.Warn().
					Err(err).
					AnErr("cursorErr", err).
					Msg("Failed to report cursor error.")
			}
		}
	}()

	return pChan, nil
}

func GetTopRecordID(
	ctx context.Context,
	coll *mongo.Collection,
	afterClusterTime bson.Timestamp,
) (option.Option[bson.RawValue], error) {
	sess, err := coll.Database().Client().StartSession(
		options.Session().SetCausalConsistency(true),
	)
	if err != nil {
		return option.None[bson.RawValue](), errors.Wrap(err, "starting session")
	}
	defer sess.EndSession(ctx)

	if err := sess.AdvanceOperationTime(&afterClusterTime); err != nil {
		return option.None[bson.RawValue](), errors.Wrap(err, "advancing operation time")
	}

	sctx := mongo.NewSessionContext(ctx, sess)

	cursor, err := coll.
		Database().
		Collection(coll.Name(), options.Collection().
			SetReadConcern(readconcern.Majority()),
		).
		Find(
			sctx,
			bson.D{},
			options.Find().
				SetSort(bson.D{{"$natural", -1}}).
				SetLimit(1).
				SetProjection(bson.D{{"_id", 0}}).
				SetShowRecordID(true),
		)

	if err != nil {
		return option.None[bson.RawValue](), errors.Wrap(
			err,
			"fetching last record ID",
		)
	}

	var docs []bson.Raw
	err = cursor.All(sctx, &docs)
	if err != nil {
		return option.None[bson.RawValue](), errors.Wrap(
			err,
			"reading last record ID",
		)
	}

	lastDoc, ok := lo.Last(docs)

	if !ok {
		return option.None[bson.RawValue](), nil
	}

	recID, err := lastDoc.LookupErr(RecordID)

	return option.Some(recID), errors.Wrapf(err, "extracting record ID (doc: %v)", lastDoc)
}
