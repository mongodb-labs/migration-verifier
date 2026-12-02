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
// range gets a partitionObjectIDs task. That range runs from minObjectID to
// the source’s greatest existing ObjectID, as of when the collection task
// creates it. (A partitionIDRange task covers the ObjectIDs above that.
// See createIDPartitioningTasks.)
//
// A partitionObjectIDs task partitions its range from the bottom up. After
// every Verifier.objectIDSplitCheckInterval partitions, it splits the rest
// of its range at the midpoint into two child tasks and completes. The
// children do likewise, so the number of partitioning cursors grows as
// needed. The workers themselves limit how many of those run at once.
//
// ObjectIDs compare bytewise, so a range’s midpoint is simple arithmetic.
// Because the root range ends at an existing ObjectID, every task’s range
// ends at or near real data. Midpoints thus follow the data rather than the
// (mostly empty) ObjectID space.
//
// Resumability:
//   - A task creates its two child tasks in order, lower range first, and
//     upserts them by (parent, lower bound). So if a task already has child
//     tasks, a prior attempt began to split, and the lower child’s bounds are
//     the split’s. The task then finishes that split rather than partition
//     again.
//   - Otherwise a task partitions its range from its lower bound. Within one
//     attempt, retries resume from the last partition created. A restart,
//     though, starts over, so its partitions may duplicate a prior attempt’s.
//     Because a task splits after objectIDSplitCheckInterval partitions, that
//     duplicates at most that many partitions.
//   - On restart, in-progress partitionObjectIDs tasks simply return to
//     “added”; nothing is deleted.

// After this many partitions, a partitionObjectIDs task splits the rest of
// its range.
const defaultObjectIDSplitCheckInterval = 100

// objectIDSplit describes how a partitionObjectIDs task divides the rest of
// its range: one child task covers [from, mid], the other [mid, the task’s
// upper bound]. (Partition bounds are inclusive.)
type objectIDSplit struct {
	from, mid bson.ObjectID
}

// objectIDPartitioningProgress tracks a partitionObjectIDs task’s
// partitioning across retries.
type objectIDPartitioningProgress struct {
	// cur is the last-created partition’s upper bound, or the task’s lower
	// bound if the task has created no partitions.
	cur bson.ObjectID

	// sinceCheck counts the partitions created since the last split check.
	sinceCheck int

	partitionsCount int
}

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

	rangeLower, err := rawToObjectID(task.QueryFilter.Partition.Key.Lower)
	if err != nil {
		return errors.Wrapf(err, "reading task %v’s lower bound", task.PrimaryKey)
	}

	rangeUpper, err := rawToObjectID(task.QueryFilter.Partition.Upper)
	if err != nil {
		return errors.Wrapf(err, "reading task %v’s upper bound", task.PrimaryKey)
	}

	logEvent := verifier.logger.Debug().
		Int("workerNum", workerNum).
		Stringer("task", task.PrimaryKey).
		Str("namespace", srcNs).
		Stringer("lowerBound", task.QueryFilter.Partition.Key.Lower).
		Stringer("upperBound", task.QueryFilter.Partition.Upper)

	priorSplitOpt, err := verifier.findObjectIDSplit(ctx, &task)
	if err != nil {
		return err
	}

	// A prior attempt already finished partitioning and began to split. A
	// restart (or a failed status update) must have interrupted it.
	if split, has := priorSplitOpt.Get(); has {
		logEvent.Msg("Found an interrupted split; finishing task.")

		return verifier.finishObjectIDSplit(ctx, &task, split, rangeUpper)
	}

	logEvent.Msg("Partitioning ObjectID range.")

	progress := objectIDPartitioningProgress{cur: rangeLower}

	var splitOpt option.Option[objectIDSplit]

	err = retry.New().WithCallback(
		func(ctx context.Context, fi *retry.FuncInfo) error {
			var err error
			splitOpt, err = verifier.partitionObjectIDsRetryable(ctx, fi, &task, &progress)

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

	logEvent = verifier.logger.Debug().
		Int("workerNum", workerNum).
		Stringer("task", task.PrimaryKey).
		Str("namespace", srcNs).
		Stringer("lowerBound", task.QueryFilter.Partition.Key.Lower).
		Stringer("upperBound", task.QueryFilter.Partition.Upper).
		Int("partitionsCreated", progress.partitionsCount)

	if split, has := splitOpt.Get(); has {
		logEvent.
			Stringer("task1LowerBound", split.from).
			Stringer("task2LowerBound", split.mid).
			Msg("Splitting this task’s remaining ObjectID range to two new tasks.")

		return verifier.finishObjectIDSplit(ctx, &task, split, rangeUpper)
	}

	logEvent.Msg("Done partitioning ObjectID range.")

	task.Status = tasks.Completed

	return errors.Wrapf(
		verifier.UpdateVerificationTask(ctx, &task),
		"updating task %v’s status",
		task.PrimaryKey,
	)
}

// partitionObjectIDsRetryable creates the given partitionObjectIDs task’s
// partitions, starting from progress.cur and advancing progress as it goes.
// It returns early, with a split, if the task should split the rest of its
// range.
func (verifier *Verifier) partitionObjectIDsRetryable(
	ctx context.Context,
	fi *retry.FuncInfo,
	task *tasks.Task,
	progress *objectIDPartitioningProgress,
) (option.Option[objectIDSplit], error) {
	srcColl := verifier.srcClientCollection(task)
	srcNs := FullName(srcColl)

	rangeUpper, err := rawToObjectID(task.QueryFilter.Partition.Upper)
	if err != nil {
		return option.None[objectIDSplit](), errors.Wrapf(err, "reading task %v’s upper bound", task.PrimaryKey)
	}

	// If a prior try created the range’s final partition, then there’s
	// nothing more to do.
	if progress.cur == rangeUpper {
		return option.None[objectIDSplit](), nil
	}

	collBytes, docsCount, err := partitions.GetSizeAndDocumentCount(ctx, verifier.logger, srcColl)
	if err != nil {
		return option.None[objectIDSplit](), errors.Wrapf(err, "getting %#q’s size", srcNs)
	}

	// insertPartition creates a partition from progress.cur to upper, then
	// advances progress.cur to upper.
	insertPartition := func(upper bson.ObjectID) error {
		_, err := verifier.insertPartitionVerificationTask(
			ctx,
			&partitions.Partition{
				Key: partitions.PartitionKey{
					Lower: bsontools.ToRawValue(progress.cur),
				},
				Ns:    task.QueryFilter.Partition.Ns,
				Upper: bsontools.ToRawValue(upper),
			},
			task.QueryFilter.ShardKeys,
			task.QueryFilter.DstNamespace(),
			option.Some(task.PrimaryKey),
		)
		if err != nil {
			return errors.Wrapf(err, "inserting partition task (%v to %v) for %#q", progress.cur, upper, srcNs)
		}

		progress.cur = upper
		progress.partitionsCount++

		fi.NoteSuccess("inserted partition #%d", progress.partitionsCount)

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
				{"$gt", progress.cur},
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
		return option.None[objectIDSplit](), errors.Wrapf(err, "opening %#q’s ObjectID sampling cursor", srcNs)
	}

	defer cursor.Close(ctx)
	cursor.SetBatchSize(1)

	for cursor.Next(ctx) {
		boundary, err := bsontools.RawLookup[bson.ObjectID](cursor.Current, "_id")
		if err != nil {
			return option.None[objectIDSplit](), errors.Wrapf(err, "reading %#q’s sampling cursor", srcNs)
		}

		if err := insertPartition(boundary); err != nil {
			return option.None[objectIDSplit](), err
		}

		progress.sinceCheck++

		if progress.sinceCheck < verifier.objectIDSplitCheckInterval {
			continue
		}

		progress.sinceCheck = 0

		// A midpoint equal to cur would leave the rest of the range
		// unsplit. That only happens if rangeUpper is at most 1 past cur.
		mid := objectIDMidpoint(progress.cur, rangeUpper)
		if mid != progress.cur {
			return option.Some(objectIDSplit{from: progress.cur, mid: mid}), nil
		}
	}

	if cursor.Err() != nil {
		return option.None[objectIDSplit](), errors.Wrapf(cursor.Err(), "iterating %#q’s ObjectID sampling cursor", srcNs)
	}

	if progress.cur != rangeUpper {
		if err := insertPartition(rangeUpper); err != nil {
			return option.None[objectIDSplit](), err
		}
	}

	return option.None[objectIDSplit](), nil
}

// findObjectIDSplit returns the split that a prior attempt to process the
// given partitionObjectIDs task began, if any. finishObjectIDSplit creates
// the lower child task first, so if any child task exists, the lower one
// does, and its bounds are the split’s.
func (verifier *Verifier) findObjectIDSplit(
	ctx context.Context,
	task *tasks.Task,
) (option.Option[objectIDSplit], error) {
	var splitOpt option.Option[objectIDSplit]

	err := retry.New().WithCallback(
		func(ctx context.Context, _ *retry.FuncInfo) error {
			var child tasks.Task

			err := verifier.verificationTaskCollection().FindOne(
				ctx,
				bson.D{
					{"parent_task_id", task.PrimaryKey},
					{"type", tasks.PartitionObjectIDs},
				},
				options.FindOne().SetSort(bson.D{
					{"query_filter.partition._id.lowerBound", 1},
				}),
			).Decode(&child)
			if errors.Is(err, mongo.ErrNoDocuments) {
				splitOpt = option.None[objectIDSplit]()
				return nil
			}
			if err != nil {
				return err
			}

			from, err := rawToObjectID(child.QueryFilter.Partition.Key.Lower)
			if err != nil {
				return errors.Wrapf(err, "reading child task %v’s lower bound", child.PrimaryKey)
			}

			mid, err := rawToObjectID(child.QueryFilter.Partition.Upper)
			if err != nil {
				return errors.Wrapf(err, "reading child task %v’s upper bound", child.PrimaryKey)
			}

			splitOpt = option.Some(objectIDSplit{from: from, mid: mid})

			return nil
		},
		"seeking task %v’s split tasks",
		task.PrimaryKey,
	).Run(ctx, verifier.logger)

	return splitOpt, err
}

// finishObjectIDSplit creates (if needed) the two child tasks for a split,
// then completes the parent task. It is idempotent.
//
// NB: This must create the lower child task first. See findObjectIDSplit.
func (verifier *Verifier) finishObjectIDSplit(
	ctx context.Context,
	task *tasks.Task,
	split objectIDSplit,
	rangeUpper bson.ObjectID,
) error {
	for _, bounds := range [][2]bson.ObjectID{
		{split.from, split.mid},
		{split.mid, rangeUpper},
	} {
		_, err := verifier.ensurePartitionObjectIDsTask(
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
		Stringer("task", task.PrimaryKey).
		Str("namespace", task.QueryFilter.Namespace).
		Stringer("splitFrom", split.from).
		Stringer("splitAt", split.mid).
		Stringer("rangeUpper", rangeUpper).
		Msg("Split ObjectID partitioning range.")

	task.Status = tasks.Completed

	return errors.Wrapf(
		verifier.UpdateVerificationTask(ctx, task),
		"updating task %v’s status",
		task.PrimaryKey,
	)
}

// findGreatestObjectID returns the source collection’s greatest ObjectID
// _id, via the _id index. Comparison operators on ObjectIDs match only
// ObjectIDs, so no type check is needed.
func (verifier *Verifier) findGreatestObjectID(
	ctx context.Context,
	srcColl *mongo.Collection,
) (option.Option[bson.ObjectID], error) {
	var result option.Option[bson.ObjectID]

	err := retry.New().WithCallback(
		func(ctx context.Context, _ *retry.FuncInfo) error {
			raw, err := partitions.ForPartitionAggregation(srcColl).FindOne(
				ctx,
				bson.D{{"_id", bson.D{
					{"$gte", minObjectID},
					{"$lte", maxObjectID},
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
		FullName(srcColl),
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
