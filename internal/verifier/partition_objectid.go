package verifier

import (
	"cmp"
	"context"

	"github.com/10gen/migration-verifier/internal/partitions"
	"github.com/10gen/migration-verifier/internal/retry"
	"github.com/10gen/migration-verifier/internal/verifier/tasks"
	"github.com/mongodb-labs/migration-tools/bsontools"
	"github.com/mongodb-labs/migration-tools/mongotools"
	"github.com/mongodb-labs/migration-tools/option"
	"github.com/pkg/errors"
	"github.com/rs/zerolog"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// ObjectID partitioning
//
// On a large collection, a single partitioning cursor (rather than the
// workers) may limit how fast generation 0 can proceed: if there are enough
// workers, some will sit idle, starved for partitions.
//
// To alleviate this, the verifier creates a dedicated partitioning mechanism
// for ObjectID ranges (the default). If a partitionIDRange task’s bounds are
// both ObjectIDs, then the task may not actually partition its entire range.
// After it creates objectIDSplitThreshold partitions, it splits
// the rest of its range at the midpoint into two child partitionIDRange tasks
// and completes. Those children tasks do likewise. Thus the number of
// partitioning cursors grows as needed.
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
//   - Otherwise a task resumes from the greatest upper bound among the
//     partitions that it created (findLatestPartitionUpperBound). This
//     happens on every retry as well as on restart.
//   - On restart, in-progress partitionIDRange tasks simply return to
//     “added”; nothing is deleted.
//
// NB: This “recursive partitioning” could work for other BSON types, including
// numbers and strings.

// defaultObjectIDSplitThreshold is the number of partitions after which an
// ObjectID range’s task splits the rest of its range.
const defaultObjectIDSplitThreshold = 100

// objectIDSplit describes how an ObjectID range’s task divides the rest of
// its range: one child task covers [from, mid], the other [mid, the task’s
// upper bound]. (Partition bounds are inclusive.)
type objectIDSplit struct {
	from, mid bson.ObjectID
}

// isObjectIDRange returns whether the given partitionIDRange task’s bounds
// are both ObjectIDs, which lets the task split its range.
func isObjectIDRange(task *tasks.Task) bool {
	return task.QueryFilter.Partition.Key.Lower.Type == bson.TypeObjectID &&
		task.QueryFilter.Partition.Upper.Type == bson.TypeObjectID
}

// processObjectIDRangeTask processes a partitionIDRange task whose bounds
// are both ObjectIDs.
func (verifier *Verifier) processObjectIDRangeTask(
	ctx context.Context,
	workerNum int,
	task tasks.Task,
) error {
	rangeUpper, err := rawToObjectID(task.QueryFilter.Partition.Upper)
	if err != nil {
		return errors.Wrapf(err, "reading task %v’s upper bound", task.PrimaryKey)
	}

	newLogEvent := func() *zerolog.Event {
		return verifier.logger.Debug().
			Int("workerNum", workerNum).
			Stringer("task", task.PrimaryKey).
			Str("namespace", task.QueryFilter.Namespace).
			Stringer("lowerBound", task.QueryFilter.Partition.Key.Lower).
			Stringer("upperBound", task.QueryFilter.Partition.Upper)
	}

	priorSplitOpt, err := verifier.findObjectIDSplit(ctx, &task)
	if err != nil {
		return err
	}

	// A prior attempt already finished partitioning and began to split. A
	// restart (or a failed status update) must have interrupted it.
	if split, has := priorSplitOpt.Get(); has {
		newLogEvent().Msg("Found an interrupted split; finishing task.")

		return verifier.finishObjectIDSplit(ctx, &task, split, rangeUpper)
	}

	newLogEvent().Msg("Partitioning ObjectID range.")

	var splitOpt option.Option[objectIDSplit]

	// After objectIDSplitThreshold partitions (in the current attempt),
	// stop partitioning in order to split the rest of the range.
	stopToSplit := func(upperBound bson.RawValue, partitionsCount int) (bool, error) {
		switch cmp.Compare(partitionsCount, verifier.objectIDSplitThreshold) {
		case -1:
			// Haven’t reached the split check interval yet.
			return false, nil
		case 1:
			// We’ve exceeded the split check interval.
			// This happens only if we declined to split (see below) after
			// the last check. In that case at most one ObjectID remains past
			// that check’s boundary, so there’s nothing worth splitting.
			return false, nil
		}

		cur, err := rawToObjectID(upperBound)
		if err != nil {
			return false, errors.Wrapf(err, "reading task %v’s partition boundary", task.PrimaryKey)
		}

		// A midpoint equal to cur would leave the rest of the range
		// unsplit. That only happens if rangeUpper is at most 1 past cur.
		mid := mongotools.ObjectIDMidpoint(cur, rangeUpper)
		if mid == cur {
			return false, nil
		}

		splitOpt = option.Some(objectIDSplit{from: cur, mid: mid})

		return true, nil
	}

	_, err = verifier.createPartitionTasksWithSampleRate(ctx, &task, stopToSplit)
	if err != nil {
		return errors.Wrapf(
			err,
			"partitioning %#q’s ObjectIDs (%v to %v)",
			task.QueryFilter.Namespace,
			task.QueryFilter.Partition.Key.Lower,
			task.QueryFilter.Partition.Upper,
		)
	}

	if split, has := splitOpt.Get(); has {
		newLogEvent().
			Stringer("task1LowerBound", split.from).
			Stringer("task2LowerBound", split.mid).
			Msg("Splitting this task’s remaining ObjectID range to two new tasks.")

		return verifier.finishObjectIDSplit(ctx, &task, split, rangeUpper)
	}

	newLogEvent().Msg("Done partitioning ObjectID range.")

	task.Status = tasks.Completed

	return errors.Wrapf(
		verifier.UpdateVerificationTask(ctx, &task),
		"updating task %v’s status",
		task.PrimaryKey,
	)
}

// findObjectIDSplit returns the split that a prior attempt to process the
// given ObjectID range’s task began, if any. finishObjectIDSplit creates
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
					{"type", tasks.PartitionIDRange},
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
		_, err := verifier.ensurePartitionIDRangeTask(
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
			task.PrimaryKey,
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

func rawToObjectID(rv bson.RawValue) (bson.ObjectID, error) {
	oid, ok := rv.ObjectIDOK()
	if !ok {
		return bson.ObjectID{}, errors.Errorf("expected ObjectID, got %s (%v)", rv.Type, rv)
	}

	return oid, nil
}
