package verifier

// Copyright (C) MongoDB, Inc. 2020-present.
//
// Licensed under the Apache License, Version 2.0 (the "License"); you may
// not use this file except in compliance with the License. You may obtain
// a copy of the License at http://www.apache.org/licenses/LICENSE-2.0

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/10gen/migration-verifier/agg"
	"github.com/10gen/migration-verifier/agg/helpers"
	"github.com/10gen/migration-verifier/internal/partitions"
	"github.com/10gen/migration-verifier/internal/retry"
	"github.com/10gen/migration-verifier/internal/types"
	"github.com/10gen/migration-verifier/internal/verifier/tasks"
	"github.com/mongodb-labs/migration-tools/option"
	"github.com/pkg/errors"
	"github.com/samber/lo"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const (
	verificationTasksCollection = "verification_tasks"
)

func (verifier *Verifier) insertCollectionVerificationTask(
	ctx context.Context,
	srcNamespace string,
	generation int,
) (*tasks.Task, error) {
	dstNamespace := srcNamespace
	if verifier.nsMap.Len() != 0 {
		var ok bool
		dstNamespace, ok = verifier.nsMap.GetDstNamespace(srcNamespace)
		if !ok {
			return nil, fmt.Errorf("could not find Namespace %s", srcNamespace)
		}
	}

	verificationTask := tasks.Task{
		PrimaryKey: bson.NewObjectID(),
		Generation: generation,
		Status:     tasks.Added,
		Type:       tasks.VerifyCollection,
		QueryFilter: tasks.QueryFilter{
			Namespace: srcNamespace,
			To:        dstNamespace,
		},
	}

	logEvent := verifier.logger.Debug().
		Any("task", verificationTask.PrimaryKey)

	if srcNamespace == dstNamespace {
		logEvent.
			Str("namespace", srcNamespace)
	} else {
		logEvent.
			Str("srcNamespace", srcNamespace).
			Str("dstNamespace", dstNamespace)
	}

	logEvent.Msg("Adding metadata task.")

	err := retry.New().WithCallback(
		func(ctx context.Context, _ *retry.FuncInfo) error {
			_, err := verifier.verificationTaskCollection().InsertOne(ctx, verificationTask)
			return err
		},
		"persisting namespace %#q's verification task",
		srcNamespace,
	).Run(ctx, verifier.logger)

	return &verificationTask, err
}

func (verifier *Verifier) ensureCreateRecheckTaskIfNeeded(
	ctx context.Context,
) error {
	verifier.assertLocked()

	newGeneration := verifier.generation

	recheckColl := verifier.getRecheckQueueCollection(newGeneration)

	return retry.New().WithCallback(
		func(ctx context.Context, _ *retry.FuncInfo) error {
			err := recheckColl.FindOne(ctx, bson.D{}).Err()
			if errors.Is(err, mongo.ErrNoDocuments) {
				verifier.logger.Info().
					Int("generation", newGeneration).
					Msg("Recheck queue is empty. Will thus not create recheck-creation task.")

				return nil
			} else if err != nil {
				return errors.Wrapf(err, "fetching %#q’s first document", recheckColl.Name())
			}

			verifier.logger.Info().
				Int("generation", newGeneration).
				Msg("Creating/resetting recheck-creation task.")

			_, err = verifier.verificationTaskCollection().UpdateOne(
				ctx,
				bson.D{
					{"generation", newGeneration},
					{"type", tasks.ProcessRecheckQueue},
				},
				mongo.Pipeline{
					{{"$set", bson.D{
						{"status", agg.Cond{
							If: agg.Or{
								agg.Eq{"$status", tasks.Processing},
								agg.Not{helpers.Exists{"$status"}},
							},
							Then: tasks.Added,
							Else: "$status",
						}},
						{"begin_time", agg.Cond{
							If: agg.Or{
								agg.Eq{"$status", tasks.Processing},
								agg.Not{helpers.Exists{"$status"}},
							},
							Then: "$$REMOVE",
							Else: "$begin_time",
						}},
					}}},
				},
				options.UpdateOne().SetUpsert(true),
			)

			return err
		},
		"persisting generation %d’s create-rechecks task",
		newGeneration,
	).Run(ctx, verifier.logger)
}

func (verifier *Verifier) InsertCollectionVerificationTask(
	ctx context.Context,
	srcNamespace string,
) (*tasks.Task, error) {
	return verifier.insertCollectionVerificationTask(ctx, srcNamespace, verifier.generation)
}

func (verifier *Verifier) InsertFailedCollectionVerificationTask(
	ctx context.Context,
	srcNamespace string,
) (*tasks.Task, error) {
	return verifier.insertCollectionVerificationTask(ctx, srcNamespace, verifier.generation+1)
}

func (verifier *Verifier) InsertPartitionVerificationTask(
	ctx context.Context,
	partition *partitions.Partition,
	shardKeys []string,
	dstNamespace string,
) (*tasks.Task, error) {
	return verifier.insertPartitionVerificationTask(
		ctx,
		partition,
		shardKeys,
		dstNamespace,
		option.None[bson.ObjectID](),
	)
}

func (verifier *Verifier) insertPartitionVerificationTask(
	ctx context.Context,
	partition *partitions.Partition,
	shardKeys []string,
	dstNamespace string,
	parentTaskID option.Option[bson.ObjectID],
) (*tasks.Task, error) {
	srcNamespace := strings.Join([]string{partition.Ns.DB, partition.Ns.Coll}, ".")

	task := tasks.Task{
		PrimaryKey: bson.NewObjectID(),
		Generation: verifier.generation,
		Status:     tasks.Added,
		Type:       tasks.VerifyDocuments,
		QueryFilter: tasks.QueryFilter{
			Partition: partition,
			ShardKeys: shardKeys,
			Namespace: srcNamespace,
			To:        dstNamespace,
		},
		ParentTaskID: parentTaskID,
	}

	err := retry.New().WithCallback(
		func(ctx context.Context, _ *retry.FuncInfo) error {
			_, err := verifier.verificationTaskCollection().InsertOne(ctx, &task)

			return err
		},
		"persisting partition verification task for %#q (%v to %v)",
		task.QueryFilter.Namespace,
		task.QueryFilter.Partition.Key.Lower,
		task.QueryFilter.Partition.Upper,
	).Run(ctx, verifier.logger)

	return &task, err
}

// ensurePartitionIDRangeTask creates (or reuses) a generation-0 task to
// partition the given namespace’s _id range. The range is stored in the task’s
// partition. If a task for the same namespace & lower bound already
// exists, this does nothing. That makes it safe to call this more than
// once for the same range (e.g., if a collection task is retried).
func (verifier *Verifier) ensurePartitionIDRangeTask(
	ctx context.Context,
	idRange *partitions.Partition,
	shardKeys []string,
	dstNamespace string,
) error {
	lo.Assertf(
		verifier.generation == 0,
		"%#q tasks are only for generation 0, not %d",
		tasks.PartitionIDRange,
		verifier.generation,
	)

	srcNamespace := strings.Join([]string{idRange.Ns.DB, idRange.Ns.Coll}, ".")

	task := tasks.Task{
		PrimaryKey: bson.NewObjectID(),
		Generation: verifier.generation,
		Status:     tasks.Added,
		Type:       tasks.PartitionIDRange,
		QueryFilter: tasks.QueryFilter{
			Partition: idRange,
			ShardKeys: shardKeys,
			Namespace: srcNamespace,
			To:        dstNamespace,
		},
	}

	return retry.New().WithCallback(
		func(ctx context.Context, _ *retry.FuncInfo) error {
			_, err := verifier.verificationTaskCollection().UpdateOne(
				ctx,
				bson.D{
					{"generation", task.Generation},
					{"type", task.Type},
					{"query_filter.namespace", srcNamespace},
					{"query_filter.partition._id.lowerBound", idRange.Key.Lower},
				},
				bson.D{
					{"$setOnInsert", task},
				},
				options.UpdateOne().SetUpsert(true),
			)

			return err
		},
		"persisting %#q task for %#q (%v to %v)",
		task.Type,
		srcNamespace,
		idRange.Key.Lower,
		idRange.Upper,
	).Run(ctx, verifier.logger)
}

// ensurePartitionObjectIDsTask creates a generation-0 task to partition the
// given namespace’s ObjectID _id range. The range is stored in the task’s
// partition.
//
// parentTaskID is the partitionObjectIDs task whose split creates this
// task. It is None for a namespace’s root partitionObjectIDs task.
//
// If a task with the same namespace, parent, & lower bound already exists,
// this leaves it unchanged. That makes it safe to call this more than once
// for the same range (e.g., if a split is interrupted).
//
// This returns the persisted task, which may predate this call. Note that
// that task’s upper bound may differ from idRange’s.
func (verifier *Verifier) ensurePartitionObjectIDsTask(
	ctx context.Context,
	idRange *partitions.Partition,
	shardKeys []string,
	dstNamespace string,
	parentTaskID option.Option[bson.ObjectID],
) (tasks.Task, error) {
	lo.Assertf(
		verifier.generation == 0,
		"%#q tasks are only for generation 0, not %d",
		tasks.PartitionObjectIDs,
		verifier.generation,
	)

	srcNamespace := strings.Join([]string{idRange.Ns.DB, idRange.Ns.Coll}, ".")

	task := tasks.Task{
		PrimaryKey: bson.NewObjectID(),
		Generation: verifier.generation,
		Status:     tasks.Added,
		Type:       tasks.PartitionObjectIDs,
		QueryFilter: tasks.QueryFilter{
			Partition: idRange,
			ShardKeys: shardKeys,
			Namespace: srcNamespace,
			To:        dstNamespace,
		},
		ParentTaskID: parentTaskID,
	}

	var parentFilter any
	if parentID, has := parentTaskID.Get(); has {
		parentFilter = parentID
	} else {
		parentFilter = bson.D{{"$exists", false}}
	}

	var persisted tasks.Task

	err := retry.New().WithCallback(
		func(ctx context.Context, _ *retry.FuncInfo) error {
			return verifier.verificationTaskCollection().FindOneAndUpdate(
				ctx,
				bson.D{
					{"generation", task.Generation},
					{"type", task.Type},
					{"query_filter.namespace", srcNamespace},
					{"parent_task_id", parentFilter},
					{"query_filter.partition._id.lowerBound", idRange.Key.Lower},
				},
				bson.D{
					{"$setOnInsert", task},
				},
				options.FindOneAndUpdate().
					SetUpsert(true).
					SetReturnDocument(options.After),
			).Decode(&persisted)
		},
		"persisting %#q task for %#q (%v to %v)",
		task.Type,
		srcNamespace,
		idRange.Key.Lower,
		idRange.Upper,
	).Run(ctx, verifier.logger)

	return persisted, err
}

func (verifier *Verifier) createDocumentRecheckTask(
	ids []bson.RawValue,
	firstMismatchTime map[int32]bson.DateTime,
	srcTimestamp option.Option[bson.Timestamp],
	dstTimestamp option.Option[bson.Timestamp],
	srcNamespace string,
	shardKeys []string,
) (*tasks.Task, error) {
	dstNamespace := srcNamespace
	if verifier.nsMap.Len() != 0 {
		var ok bool
		dstNamespace, ok = verifier.nsMap.GetDstNamespace(srcNamespace)
		if !ok {
			return nil, fmt.Errorf("could not find namespace %s", srcNamespace)
		}
	}

	return &tasks.Task{
		PrimaryKey: bson.NewObjectID(),
		Generation: verifier.generation,
		Ids:        ids,
		Status:     tasks.Added,
		Type:       tasks.VerifyDocuments,
		QueryFilter: tasks.QueryFilter{
			Namespace: srcNamespace,
			To:        dstNamespace,
			ShardKeys: shardKeys,
		},
		DocumentsCount:    types.DocumentCount(len(ids)),
		FirstMismatchTime: firstMismatchTime,
		SrcTimestamp:      srcTimestamp,
		DstTimestamp:      dstTimestamp,
	}, nil
}

func (verifier *Verifier) insertDocumentRecheckTasks(
	ctx context.Context,
	tasks []bson.Raw,
) error {
	err := retry.New().WithCallback(
		func(ctx context.Context, _ *retry.FuncInfo) error {
			_, err := verifier.verificationTaskCollection().InsertMany(ctx, tasks)

			return err
		},
		"persisting %d recheck tasks",
		len(tasks),
	).Run(ctx, verifier.logger)

	return err
}

// FindNextVerifyTaskAndUpdate claims the current generation’s next available
// task. It claims tasks.PriorityTypes first, in that order, and other
// (non-primary) types only when no priority task is available.
func (verifier *Verifier) FindNextVerifyTaskAndUpdate(
	ctx context.Context,
) (option.Option[tasks.Task], error) {
	var taskOpt option.Option[tasks.Task]

	err := retry.New().WithCallback(
		func(ctx context.Context, _ *retry.FuncInfo) error {
			var err error

			taskOpt, err = verifier.claimTask(
				ctx,
				bson.D{{"$in", tasks.PriorityTypes}},
				option.Some(bson.D{{"type", 1}}),
			)
			if err != nil || taskOpt.IsSome() {
				return err
			}

			taskOpt, err = verifier.claimTask(
				ctx,
				bson.D{{"$nin", append(slices.Clone(tasks.PriorityTypes), tasks.Primary)}},
				option.None[bson.D](),
			)

			return err
		},
		"finding next task to do in generation %d",
		verifier.generation,
	).Run(ctx, verifier.logger)

	return taskOpt, err
}

func (verifier *Verifier) claimTask(
	ctx context.Context,
	typeFilter bson.D,
	sortOpt option.Option[bson.D],
) (option.Option[tasks.Task], error) {
	opts := options.FindOneAndUpdate().SetReturnDocument(options.After)
	if sort, hasSort := sortOpt.Get(); hasSort {
		opts.SetSort(sort)
	}

	var task tasks.Task

	err := verifier.verificationTaskCollection().FindOneAndUpdate(
		ctx,
		bson.D{
			{"generation", verifier.generation},
			{"type", typeFilter},
			{"status", tasks.Added},
		},
		bson.D{
			{"$set", bson.D{
				{"status", tasks.Processing},
				{"begin_time", time.Now()},
			}},
		},
		opts,
	).Decode(&task)

	if errors.Is(err, mongo.ErrNoDocuments) {
		return option.None[tasks.Task](), nil
	}

	if err != nil {
		return option.None[tasks.Task](), err
	}

	return option.Some(task), nil
}

func (verifier *Verifier) UpdateVerificationTask(ctx context.Context, task *tasks.Task) error {
	start := time.Now()

	err := retry.New().WithCallback(
		func(ctx context.Context, _ *retry.FuncInfo) error {
			result, err := verifier.verificationTaskCollection().UpdateOne(
				ctx,
				bson.M{"_id": task.PrimaryKey},
				bson.M{
					"$set": bson.M{
						"status":                       task.Status,
						"documents_count":              task.DocumentsCount,
						"found_source_documents_count": task.FoundSourceDocumentsCount,
						"source_bytes_count":           task.SourceBytesCount,
					},
				},
			)
			if err != nil {
				return err
			}
			if result.MatchedCount == 0 {
				return TaskError{
					Code:    ErrorUpdateTask,
					Message: fmt.Sprintf(`no matched task updated: "%v"`, task.PrimaryKey),
				}
			}

			return err
		},
		"updating task %v (namespace %#q)",
		task.PrimaryKey,
		task.QueryFilter.Namespace,
	).Run(ctx, verifier.logger)
	if err != nil {
		return err
	}

	verifier.getMetrics().recordTaskUpdateDuration(ctx, time.Since(start))

	return nil
}

func (verifier *Verifier) CreatePrimaryTaskIfNeeded(ctx context.Context) (bool, error) {
	ownerSetId := bson.NewObjectID()

	var created bool

	err := retry.New().WithCallback(
		func(ctx context.Context, _ *retry.FuncInfo) error {
			result, err := verifier.verificationTaskCollection().UpdateOne(
				ctx,
				bson.M{"type": tasks.Primary},
				bson.M{
					"$setOnInsert": bson.M{
						"_id":    ownerSetId,
						"type":   tasks.Primary,
						"status": tasks.Added,
					},
				},
				options.UpdateOne().SetUpsert(true),
			)
			if err != nil {
				return err
			}

			created = result.UpsertedID == ownerSetId

			return nil
		},
		"ensuring primary task's existence",
	).Run(ctx, verifier.logger)

	return created, err
}

func (verifier *Verifier) UpdatePrimaryTaskComplete(ctx context.Context) error {
	return retry.New().WithCallback(
		func(ctx context.Context, _ *retry.FuncInfo) error {
			result, err := verifier.verificationTaskCollection().UpdateMany(
				ctx,
				bson.M{"type": tasks.Primary},
				bson.M{
					"$set": bson.M{
						"status": tasks.Completed,
					},
				},
			)
			if err != nil {
				return err
			}
			if result.MatchedCount == 0 {
				return TaskError{
					Code:    ErrorUpdateTask,
					Message: `no primary task found`,
				}
			}

			return nil
		},
		"noting completion of primary task",
	).Run(ctx, verifier.logger)
}
