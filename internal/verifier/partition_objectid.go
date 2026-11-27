package verifier

import (
	"context"

	"github.com/10gen/migration-verifier/internal/partitions"
	"github.com/10gen/migration-verifier/internal/retry"
	"github.com/10gen/migration-verifier/internal/verifier/tasks"
	"github.com/mongodb-labs/migration-tools/bsontools"
	"github.com/mongodb-labs/migration-tools/option"
	"github.com/pkg/errors"
	"github.com/samber/lo"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// ObjectID partitioning
//
// On a large collection, a single partitioning cursor (rather than the
// workers) limits how fast generation 0 can proceed: workers sit idle,
// waiting for partitions.
//
// Most large collections’ _ids are ObjectIDs. So a collection’s ObjectID
// range, [minObjectID, maxObjectID], gets a partitionObjectIDs task.
//
// A partitionObjectIDs task partitions its range from the bottom up. After
// every Verifier.objectIDSplitCheckInterval partitions, if any ObjectIDs
// remain, it splits the remainder at its midpoint into two child tasks and
// completes. The children do likewise, so the number of partitioning
// cursors grows as needed. The workers themselves limit how many of those
// run at once.
//
// ObjectIDs compare bytewise, so a range’s midpoint is simple arithmetic.
// Midpoints are computed between the current position and the range’s
// greatest existing ObjectID, so splits follow the data rather than the
// (mostly empty) ObjectID space.
//
// Resumability: every step is idempotent or recoverable from persisted state.
//   - A task resumes from the greatest upper bound among the partitions that
//     it created (findLatestPartitionUpperBound).
//   - A task records its split decision (OIDSplit) before creating its
//     children, and children are upserted by (parent, lower bound). A
//     restart thus finishes an interrupted split rather than duplicating it,
//     and a task that has split never partitions again.
//   - On restart, in-progress partitionObjectIDs tasks simply return to
//     “added”; nothing is deleted.

// After this many partitions, a partitionObjectIDs task splits the rest of
// its range.
const defaultObjectIDSplitCheckInterval = 100

// ProcessPartitionObjectIDsTask processes a partitionObjectIDs task.
func (verifier *Verifier) ProcessPartitionObjectIDsTask(
	ctx context.Context,
	workerNum int,
	task tasks.Task,
) error {
	lo.Assertf(
		task.Type == tasks.PartitionObjectIDs,
		"task %v type should be %#q but is %#q",
		task.PrimaryKey,
		tasks.PartitionObjectIDs,
		task.Type,
	)

	srcNs := task.QueryFilter.Namespace

	rangeUpper, err := rawToObjectID(task.QueryFilter.Partition.Upper)
	if err != nil {
		return errors.Wrapf(err, "reading task %v’s upper bound", task.PrimaryKey)
	}

	// A persisted split means that this task already finished partitioning.
	// A restart may have interrupted it while it created its children.
	if split, has := task.OIDSplit.Get(); has {
		return verifier.finishObjectIDSplit(ctx, &task, split, rangeUpper)
	}

	verifier.logger.Debug().
		Int("workerNum", workerNum).
		Any("task", task.PrimaryKey).
		Str("namespace", srcNs).
		Stringer("lowerBound", task.QueryFilter.Partition.Key.Lower).
		Stringer("upperBound", task.QueryFilter.Partition.Upper).
		Msg("Partitioning ObjectID range.")

	var splitOpt option.Option[tasks.OIDSplit]

	err = retry.New().WithCallback(
		func(ctx context.Context, fi *retry.FuncInfo) error {
			var err error
			splitOpt, err = verifier.partitionObjectIDsRetryable(ctx, fi, &task)

			return err
		},
		"partitioning %#q’s ObjectIDs (%v to %v)",
		srcNs,
		task.QueryFilter.Partition.Key.Lower,
		task.QueryFilter.Partition.Upper,
	).Run(ctx, verifier.logger)
	if err != nil {
		return err
	}

	if split, has := splitOpt.Get(); has {
		return verifier.persistAndFinishObjectIDSplit(ctx, &task, split, rangeUpper)
	}

	verifier.logger.Debug().
		Int("workerNum", workerNum).
		Any("task", task.PrimaryKey).
		Str("namespace", srcNs).
		Stringer("lowerBound", task.QueryFilter.Partition.Key.Lower).
		Stringer("upperBound", task.QueryFilter.Partition.Upper).
		Msg("Done partitioning ObjectID range.")

	task.Status = tasks.Completed

	return errors.Wrapf(
		verifier.UpdateVerificationTask(ctx, &task),
		"updating task %v’s status",
		task.PrimaryKey,
	)
}

// partitionObjectIDsRetryable creates the given partitionObjectIDs task’s
// partitions, resuming from the last one that it created. It returns early,
// with a split, if the task should split the rest of its range.
func (verifier *Verifier) partitionObjectIDsRetryable(
	ctx context.Context,
	fi *retry.FuncInfo,
	task *tasks.Task,
) (option.Option[tasks.OIDSplit], error) {
	srcColl := verifier.srcClientCollection(task)
	srcNs := FullName(srcColl)

	rangeLower, err := rawToObjectID(task.QueryFilter.Partition.Key.Lower)
	if err != nil {
		return option.None[tasks.OIDSplit](), errors.Wrapf(err, "reading task %v’s lower bound", task.PrimaryKey)
	}

	rangeUpper, err := rawToObjectID(task.QueryFilter.Partition.Upper)
	if err != nil {
		return option.None[tasks.OIDSplit](), errors.Wrapf(err, "reading task %v’s upper bound", task.PrimaryKey)
	}

	cur := rangeLower

	resumeFromOpt, err := verifier.findLatestPartitionUpperBound(ctx, task.PrimaryKey)
	if err != nil {
		return option.None[tasks.OIDSplit](), err
	}

	if resumeFrom, has := resumeFromOpt.Get(); has {
		cur, err = rawToObjectID(resumeFrom)
		if err != nil {
			return option.None[tasks.OIDSplit](), errors.Wrapf(err, "reading resume point")
		}

		// If the range’s final partition already exists, then there’s
		// nothing more to do.
		if cur == rangeUpper {
			return option.None[tasks.OIDSplit](), nil
		}

		verifier.logger.Info().
			Any("task", task.PrimaryKey).
			Str("namespace", srcNs).
			Any("resumeFrom", cur).
			Msg("Resuming partitioning from last-created partition’s upper bound.")
	}

	collBytes, docsCount, isCapped, err := partitions.GetSizeAndDocumentCount(ctx, verifier.logger, srcColl)
	if err != nil {
		return option.None[tasks.OIDSplit](), errors.Wrapf(err, "getting %#q’s size", srcNs)
	}

	partitionsCount := 0

	insertPartition := func(lower, upper bson.ObjectID) error {
		_, err := verifier.insertPartitionVerificationTask(
			ctx,
			&partitions.Partition{
				Key: partitions.PartitionKey{
					Lower: bsontools.ToRawValue(lower),
				},
				Ns:       task.QueryFilter.Partition.Ns,
				Upper:    bsontools.ToRawValue(upper),
				IsCapped: isCapped,
			},
			task.QueryFilter.ShardKeys,
			task.QueryFilter.DstNamespace(),
			option.Some(task.PrimaryKey),
		)
		if err != nil {
			return errors.Wrapf(err, "inserting partition task (%v to %v) for %#q", lower, upper, srcNs)
		}

		partitionsCount++

		fi.NoteSuccess("inserted partition #%d", partitionsCount)

		return nil
	}

	// Partitions’ bounds are inclusive, so any document whose _id equals cur
	// is already in the last partition. Hence $gt rather than $gte.
	//
	// Because both bounds are ObjectIDs, type bracketing limits this to
	// ObjectIDs, which is what we want.
	pipeline := appendSampleRateStage(
		mongo.Pipeline{
			{{"$match", bson.D{{"_id", bson.D{
				{"$gt", cur},
				{"$lte", rangeUpper},
			}}}}},
			// NB: $sort MUST precede $project in order to avoid a blocking
			// sort in pre-v6 server versions.
			{{"$sort", bson.D{{"_id", 1}}}},
			{{"$project", bson.D{{"_id", 1}}}},
		},
		collBytes,
		docsCount,
		verifier.partitionSizeInBytes,
	)

	cursor, err := partitions.ForPartitionAggregation(srcColl).Aggregate(
		ctx,
		pipeline,
		options.Aggregate().
			SetBatchSize(1).
			SetHint(bson.D{{"_id", 1}}),
	)
	if err != nil {
		return option.None[tasks.OIDSplit](), errors.Wrapf(err, "opening %#q’s ObjectID sampling cursor", srcNs)
	}

	defer cursor.Close(ctx)
	cursor.SetBatchSize(1)

	sinceCheck := 0

	for cursor.Next(ctx) {
		boundary, err := bsontools.RawLookup[bson.ObjectID](cursor.Current, "_id")
		if err != nil {
			return option.None[tasks.OIDSplit](), errors.Wrapf(err, "reading %#q’s sampling cursor", srcNs)
		}

		if err := insertPartition(cur, boundary); err != nil {
			return option.None[tasks.OIDSplit](), err
		}

		cur = boundary
		sinceCheck++

		if sinceCheck < verifier.objectIDSplitCheckInterval {
			continue
		}

		sinceCheck = 0

		splitOpt, err := verifier.findObjectIDSplit(ctx, srcColl, cur, rangeUpper)
		if err != nil {
			return option.None[tasks.OIDSplit](), err
		}

		if splitOpt.IsSome() {
			return splitOpt, nil
		}
	}

	if cursor.Err() != nil {
		return option.None[tasks.OIDSplit](), errors.Wrapf(cursor.Err(), "iterating %#q’s ObjectID sampling cursor", srcNs)
	}

	if cur != rangeUpper {
		if err := insertPartition(cur, rangeUpper); err != nil {
			return option.None[tasks.OIDSplit](), err
		}
	}

	return option.None[tasks.OIDSplit](), nil
}

// findObjectIDSplit returns a split of the task’s remaining range,
// [cur, rangeUpper], at the midpoint between cur and the range’s greatest
// existing ObjectID. It returns None if no ObjectIDs remain past cur.
func (verifier *Verifier) findObjectIDSplit(
	ctx context.Context,
	srcColl *mongo.Collection,
	cur, rangeUpper bson.ObjectID,
) (option.Option[tasks.OIDSplit], error) {
	lastOIDOpt, err := verifier.findGreatestObjectID(ctx, srcColl, cur, rangeUpper)
	if err != nil {
		return option.None[tasks.OIDSplit](), errors.Wrapf(err, "seeking greatest ObjectID in range")
	}

	lastOID, has := lastOIDOpt.Get()
	if !has {
		return option.None[tasks.OIDSplit](), nil
	}

	mid := objectIDMidpoint(cur, lastOID)
	if mid == cur {
		return option.None[tasks.OIDSplit](), nil
	}

	return option.Some(tasks.OIDSplit{From: cur, Mid: mid}), nil
}

// persistAndFinishObjectIDSplit records the split decision on the task, then
// creates the children and completes the task. Once the decision is
// persisted, a restart will finish the split instead of partitioning again.
func (verifier *Verifier) persistAndFinishObjectIDSplit(
	ctx context.Context,
	task *tasks.Task,
	split tasks.OIDSplit,
	rangeUpper bson.ObjectID,
) error {
	err := retry.New().WithCallback(
		func(ctx context.Context, _ *retry.FuncInfo) error {
			_, err := verifier.verificationTaskCollection().UpdateOne(
				ctx,
				bson.D{{"_id", task.PrimaryKey}},
				bson.D{{"$set", bson.D{{"oid_split", split}}}},
			)

			return err
		},
		"recording task %v’s split",
		task.PrimaryKey,
	).Run(ctx, verifier.logger)
	if err != nil {
		return err
	}

	task.OIDSplit = option.Some(split)

	return verifier.finishObjectIDSplit(ctx, task, split, rangeUpper)
}

// finishObjectIDSplit creates (if needed) the two child tasks for a recorded
// split, then completes the parent task. It is idempotent.
func (verifier *Verifier) finishObjectIDSplit(
	ctx context.Context,
	task *tasks.Task,
	split tasks.OIDSplit,
	rangeUpper bson.ObjectID,
) error {
	for _, bounds := range [][2]bson.ObjectID{
		{split.From, split.Mid},
		{split.Mid, rangeUpper},
	} {
		err := verifier.ensurePartitionObjectIDsTask(
			ctx,
			&partitions.Partition{
				Key: partitions.PartitionKey{
					Lower: bsontools.ToRawValue(bounds[0]),
				},
				Ns:    task.QueryFilter.Partition.Ns,
				Upper: bsontools.ToRawValue(bounds[1]),
			},
			task.QueryFilter.ShardKeys,
			task.QueryFilter.DstNamespace(),
			option.Some(task.PrimaryKey),
		)
		if err != nil {
			return errors.Wrapf(
				err,
				"creating child of task %v (%v to %v)",
				task.PrimaryKey,
				bounds[0],
				bounds[1],
			)
		}
	}

	verifier.logger.Debug().
		Any("task", task.PrimaryKey).
		Str("namespace", task.QueryFilter.Namespace).
		Any("splitFrom", split.From).
		Any("splitAt", split.Mid).
		Any("rangeUpper", rangeUpper).
		Msg("Split ObjectID partitioning range.")

	task.Status = tasks.Completed

	return errors.Wrapf(
		verifier.UpdateVerificationTask(ctx, task),
		"updating task %v’s status",
		task.PrimaryKey,
	)
}

// findGreatestObjectID returns the greatest ObjectID _id in [lower, upper]
// on the source, via the _id index. Comparison operators on ObjectIDs match
// only ObjectIDs, so no type check is needed.
func (verifier *Verifier) findGreatestObjectID(
	ctx context.Context,
	srcColl *mongo.Collection,
	lower, upper bson.ObjectID,
) (option.Option[bson.ObjectID], error) {
	var result option.Option[bson.ObjectID]

	err := retry.New().WithCallback(
		func(ctx context.Context, _ *retry.FuncInfo) error {
			raw, err := partitions.ForPartitionAggregation(srcColl).FindOne(
				ctx,
				bson.D{{"_id", bson.D{
					{"$gte", lower},
					{"$lte", upper},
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
		"seeking greatest ObjectID _id in %#q (%v to %v)",
		FullName(srcColl),
		lower,
		upper,
	).Run(ctx, verifier.logger)

	return result, err
}

func rawToObjectID(rv bson.RawValue) (bson.ObjectID, error) {
	oid, ok := rv.ObjectIDOK()
	if !ok {
		return bson.ObjectID{}, errors.Errorf("expected ObjectID, got %s (%v)", rv.Type, rv)
	}

	return oid, nil
}
