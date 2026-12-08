package verifier

import (
	"context"
	"fmt"

	"github.com/10gen/migration-verifier/internal/partitions"
	"github.com/10gen/migration-verifier/internal/retry"
	"github.com/10gen/migration-verifier/internal/util"
	"github.com/10gen/migration-verifier/internal/verifier/tasks"
	"github.com/10gen/migration-verifier/mmongo"
	"github.com/10gen/migration-verifier/mslices"
	"github.com/mongodb-labs/migration-tools/bsontools"
	"github.com/mongodb-labs/migration-tools/option"
	"github.com/pkg/errors"
	"github.com/samber/lo"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

var (
	minKey = bsontools.ToRawValue(bson.MinKey{})
	maxKey = bsontools.ToRawValue(bson.MaxKey{})
	minOID = bsontools.ToRawValue(bson.NilObjectID)
)

// createPartitionIDRangeTasks creates the partitionIDRange tasks that
// partition the given collection task’s namespace. It returns the number of
// tasks.
//
// The ranges are (inclusive):
//   - MinKey to nil/zero ObjectID
//   - Nil/zero ObjectID to the source’s greatest existing ObjectID (G)
//   - G to MaxKey
//
// Ending the ObjectID range at G, rather than at the highest possible
// ObjectID, keeps that range within the data.
//
// If the source has no ObjectID _ids (or G is the lowest possible
// ObjectID), a single range spans MinKey to MaxKey.
//
// As with adjacent partitions, each range starts where the prior one ends.
// This avoids gaps between adjacent ranges.
func (verifier *Verifier) createPartitionIDRangeTasks(
	ctx context.Context,
	task *tasks.Task,
	shardKeyFields []string,
) (int, error) {
	srcColl := verifier.srcClientCollection(task)
	dstNs := FullName(verifier.dstClientCollection(task))

	ensureTask := func(lower, upper bson.RawValue) (tasks.Task, error) {
		rangeTask, err := verifier.ensurePartitionIDRangeTask(
			ctx,
			&partitions.Partition{
				Key: partitions.PartitionKey{
					Lower: lower,
				},
				Ns: &partitions.Namespace{
					srcColl.Database().Name(),
					srcColl.Name(),
				},
				Upper: upper,
			},
			shardKeyFields,
			dstNs,
			task.PrimaryKey,
		)

		return rangeTask, errors.Wrapf(
			err,
			"creating %#q task for %#q (%v to %v)",
			tasks.PartitionIDRange,
			FullName(srcColl),
			lower,
			upper,
		)
	}

	greatestOID, err := partitions.FindGreatestObjectID(ctx, verifier.logger, srcColl)
	if err != nil {
		return 0, errors.Wrapf(err, "seeking %#q’s greatest ObjectID _id", FullName(srcColl))
	}

	// The upper bounds of all ranges but the last, which ends at MaxKey.
	var uppers []bson.RawValue
	if oid, has := greatestOID.Get(); has && oid != bson.NilObjectID {
		uppers = mslices.Of(minOID, bsontools.ToRawValue(oid))
	}

	// If this collection task is a retry, a prior attempt may already have
	// created some of these range tasks, with different bounds. (G may have
	// changed since then, or the source may have gained or lost all of its
	// ObjectIDs.) ensurePartitionIDRangeTask leaves such a task unchanged, so
	// its persisted upper bound may differ from the one we just planned.
	//
	// Thus, each range must start at the prior range task’s *persisted* upper
	// bound, not its planned one. For example, if a prior attempt created
	// [minOID, G1], and G is now G2:
	//   - If G2 > G1, starting the next range at G2 would leave (G1, G2]
	//     unverified.
	//   - If G2 < G1, it would verify [G2, G1] twice.
	//
	// We stop once a range reaches MaxKey, which might happen sooner than
	// planned (e.g., if a prior attempt saw no ObjectIDs and created a single
	// range).
	lower := minKey
	tasksCount := 0

	for !lower.Equal(maxKey) {
		upper := lo.NthOr(uppers, tasksCount, maxKey)

		// An empty range would make this loop spin forever.
		lo.Assertf(
			!lower.Equal(upper),
			"%#q task’s bounds (both %v) must not match",
			tasks.PartitionIDRange,
			lower,
		)

		rangeTask, err := ensureTask(lower, upper)
		if err != nil {
			return 0, fmt.Errorf("ensure _id partition task between %s and %s: %w", lower, upper, err)
		}

		// NB: This may differ from upper. See above.
		lower = rangeTask.QueryFilter.Partition.Upper
		tasksCount++
	}

	return tasksCount, nil
}

// ProcessPartitionIDRangeTask processes a partitionIDRange task.
func (verifier *Verifier) ProcessPartitionIDRangeTask(
	ctx context.Context,
	workerNum int,
	task tasks.Task,
) error {
	lo.Assertf(
		task.Type == tasks.PartitionIDRange,
		"task %v type should be %#q but is %#q",
		task.PrimaryKey,
		tasks.PartitionIDRange,
		task.Type,
	)

	if isObjectIDRange(&task) {
		return verifier.processObjectIDRangeTask(ctx, workerNum, task)
	}

	verifier.logger.Debug().
		Int("workerNum", workerNum).
		Any("task", task.PrimaryKey).
		Str("namespace", task.QueryFilter.Namespace).
		Stringer("lowerBound", task.QueryFilter.Partition.Key.Lower).
		Stringer("upperBound", task.QueryFilter.Partition.Upper).
		Msg("Partitioning _id range.")

	partitionsCount, err := verifier.createPartitionTasksWithSampleRate(ctx, &task, nil)
	if err != nil {
		return errors.Wrapf(
			err,
			"partitioning %#q’s _id range (%v to %v)",
			task.QueryFilter.Namespace,
			task.QueryFilter.Partition.Key.Lower,
			task.QueryFilter.Partition.Upper,
		)
	}

	verifier.logger.Debug().
		Int("workerNum", workerNum).
		Any("task", task.PrimaryKey).
		Str("namespace", task.QueryFilter.Namespace).
		Stringer("lowerBound", task.QueryFilter.Partition.Key.Lower).
		Stringer("upperBound", task.QueryFilter.Partition.Upper).
		Int("partitionsCount", partitionsCount).
		Msg("Done partitioning _id range.")

	task.Status = tasks.Completed

	return errors.Wrapf(
		verifier.UpdateVerificationTask(ctx, &task),
		"updating task %v’s status",
		task.PrimaryKey,
	)
}

// findLatestPartitionUpperBound returns the highest upper bound among the
// verify-documents tasks created by the partitionIDRange task with the given
// task ID. This lets us resume partitioning from where we last stopped.
func (verifier *Verifier) findLatestPartitionUpperBound(
	ctx context.Context,
	parentTaskID bson.ObjectID,
) (option.Option[bson.RawValue], error) {
	result := verifier.verificationTaskCollection().FindOne(
		ctx,
		bson.D{
			{"parent_task_id", parentTaskID},

			// A task that splits its range creates both verify-documents and
			// partitionIDRange tasks. We specifically need the former.
			{"type", tasks.VerifyDocuments},
		},
		options.FindOne().
			SetSort(bson.D{
				{"query_filter.partition.upperBound", -1},
			}),
	)

	task := tasks.Task{}
	if err := result.Decode(&task); err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return option.None[bson.RawValue](), nil
		}

		return option.None[bson.RawValue](), errors.Wrap(err, "finding latest partition")
	}

	if task.QueryFilter.Partition == nil {
		return option.None[bson.RawValue](), fmt.Errorf("nil partition … shouldn’t happen?!? task=%+v", task)
	}

	return option.Some(task.QueryFilter.Partition.Upper), nil
}

// stopPartitioningFunc is called after each partition is created, with that
// partition’s upper bound and the number of partitions that the current
// attempt has created. If it returns true, partitioning stops there, and the
// rest of the range gets no partitions.
type stopPartitioningFunc func(upperBound bson.RawValue, partitionsCount int) (bool, error)

// createPartitionTasksWithSampleRate creates the given partitioning task’s
// partitions, resuming from the last one that it created. stop is optional.
func (verifier *Verifier) createPartitionTasksWithSampleRate(
	ctx context.Context,
	task *tasks.Task,
	stop stopPartitioningFunc,
) (int, error) {
	lo.Assertf(
		verifier.srcHasSampleRate(),
		"$sampleRate support required",
	)

	var partitionsCount int

	err := retry.New().WithCallback(
		func(ctx context.Context, fi *retry.FuncInfo) error {
			var err error

			partitionsCount, err = verifier.createPartitionTasksWithSampleRateRetryable(
				ctx,
				fi,
				task,
				stop,
			)

			return err
		},
		"partitioning %#q (%v to %v)",
		task.QueryFilter.Namespace,
		task.QueryFilter.Partition.Key.Lower,
		task.QueryFilter.Partition.Upper,
	).Run(ctx, verifier.logger)

	return partitionsCount, err
}

func (verifier *Verifier) createPartitionTasksWithSampleRateRetryable(
	ctx context.Context,
	fi *retry.FuncInfo,
	task *tasks.Task,
	stop stopPartitioningFunc,
) (int, error) {
	srcColl := verifier.srcClientCollection(task)
	srcNs := FullName(srcColl)
	shardFields := task.QueryFilter.ShardKeys

	rangeLower := task.QueryFilter.Partition.Key.Lower
	rangeUpper := task.QueryFilter.Partition.Upper

	pipeline := mongo.Pipeline{
		// NB: $sort MUST precede $project in order to avoid a blocking sort
		// in pre-v6 server versions.
		{{"$sort", bson.D{{"_id", 1}}}},
		{{"$project", bson.D{{"_id", 1}}}},
	}

	// If this is a retry, we want to resume from the last-created partition’s
	// upper bound. That way we avoid duplicated work. It also means that if,
	// for some reason, partitioning *always* fails midway, we still make progress.
	latestUpper, err := verifier.findLatestPartitionUpperBound(ctx, task.PrimaryKey)
	if err != nil {
		return 0, fmt.Errorf("find latest partition upper bound: %w", err)
	}

	if resumeFrom, has := latestUpper.Get(); has {
		// If the range’s final partition already exists, then there’s
		// nothing more to do.
		if resumeFrom.Equal(rangeUpper) {
			return 0, nil
		}

		verifier.logger.Info().
			Stringer("task", task.PrimaryKey).
			Str("namespace", srcNs).
			Stringer("resumeFrom", resumeFrom).
			Msg("Resuming partitioning from last-created partition’s upper bound.")
	}

	// We want to create partitions starting where we left off. So use
	// the last-created partition’s upper bound, if there is one, as our
	// new lower bound.
	lowerBound := latestUpper.OrElse(rangeLower)

	predicates, err := partitions.FilterIdBounds(
		verifier.srcClusterInfo,
		lowerBound,
		rangeUpper,
	)
	if err != nil {
		return 0, errors.Wrapf(err, "getting _id filter predicates (%v to %v)", lowerBound, rangeUpper)
	}

	var filter bson.D
	switch len(predicates) {
	case 2:
		filter = bson.D{{"$and", predicates}}
	case 1:
		filter = predicates[0]
	default:
		panic("no filter predicates??")
	}

	pipeline = append(
		pipeline,
		bson.D{{"$match", filter}},
	)

	idealPartitionBytes := verifier.partitionSizeInBytes

	collBytes, docsCount, err := partitions.GetSizeAndDocumentCount(
		ctx,
		verifier.logger,
		srcColl,
	)
	if err != nil {
		return 0, errors.Wrapf(err, "getting %#q’s size", srcNs)
	}

	dstNs := FullName(verifier.dstClientCollection(task))

	partitionsCount := 0

	createAndInsertPartition := func(lowerBound, upperBound bson.RawValue) error {
		partition := partitions.Partition{
			Key: partitions.PartitionKey{
				Lower: lowerBound,
			},
			Ns: &partitions.Namespace{
				srcColl.Database().Name(),
				srcColl.Name(),
			},
			Upper: upperBound,
		}

		_, err := verifier.insertPartitionVerificationTask(
			ctx,
			&partition,
			shardFields,
			dstNs,
			option.Some(task.PrimaryKey),
		)
		if err != nil {
			return errors.Wrapf(
				err,
				"inserting partition task for namespace %#q",
				srcNs,
			)
		}

		partitionsCount++

		fi.NoteSuccess("inserted partition #%d", partitionsCount)

		return nil
	}

	idealNumPartitions := util.DivideToF64(collBytes, idealPartitionBytes)

	docsPerPartition := util.DivideToF64(docsCount, idealNumPartitions)

	sampleRate := util.DivideToF64(1, docsPerPartition)

	if sampleRate > 0 && sampleRate < 1 {
		pipeline = append(
			pipeline,
			bson.D{
				{"$match", bson.D{
					{"$sampleRate", sampleRate},
				}},
			},
		)
	}

	cursor, err := partitions.ForPartitionAggregation(srcColl).Aggregate(
		ctx,
		pipeline,
		options.Aggregate().
			SetBatchSize(1).
			SetHint(bson.D{{"_id", 1}}),
	)
	if err != nil {
		return 0, errors.Wrapf(err, "opening %#q’s sampling cursor", srcNs)
	}

	defer cursor.Close(ctx)
	cursor.SetBatchSize(1)

	for cursor.Next(ctx) {
		upperBound, err := cursor.Current.LookupErr("_id")
		if err != nil {
			return 0, errors.Wrapf(err, "fetching %#q from %#q’s sampling cursor", "_id", srcNs)
		}

		// A partition with identical lower and upper bounds is useless.
		if upperBound.Equal(lowerBound) {
			continue
		}

		err = createAndInsertPartition(lowerBound, upperBound)
		if err != nil {
			return 0, err
		}

		lowerBound = upperBound

		if stop != nil {
			stopNow, err := stop(upperBound, partitionsCount)
			if err != nil {
				return 0, err
			}

			if stopNow {
				return partitionsCount, nil
			}
		}
	}

	if cursor.Err() != nil {
		return 0, errors.Wrapf(cursor.Err(), "iterating %#q’s sampling cursor", srcNs)
	}

	// As above, a partition with identical bounds is useless. (This happens
	// if the last sampled _id is the range’s upper bound.)
	if !lowerBound.Equal(rangeUpper) {
		err = createAndInsertPartition(lowerBound, rangeUpper)
		if err != nil {
			return 0, err
		}
	}

	return partitionsCount, nil
}

func (v *Verifier) srcHasSampleRate() bool {
	return mmongo.VersionAtLeast(v.srcClusterInfo.VersionArray, 4, 4)
}
