package verifier

import (
	"slices"
	"time"

	"github.com/10gen/migration-verifier/internal/verifier/tasks"
	"github.com/10gen/migration-verifier/mbson"
	"github.com/10gen/migration-verifier/mslices"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func (suite *IntegrationTestSuite) TestEnsureCreateRecheckTaskIfNeeded() {
	ctx := suite.Context()

	suite.Run("no recheck queue docs → no task created", func() {
		verifier := suite.BuildVerifier()
		verifier.mux.Lock()
		verifier.generation = 1
		err := verifier.ensureCreateRecheckTaskIfNeeded(ctx)
		verifier.mux.Unlock()
		suite.Require().NoError(err)

		count, err := verifier.verificationTaskCollection().CountDocuments(
			ctx,
			bson.M{"type": tasks.ProcessRecheckQueue},
		)
		suite.Require().NoError(err)
		suite.Assert().Zero(count, "no ProcessRecheckQueue task should exist when queue is empty")
	})

	suite.Run("recheck queue has docs → task created with correct generation and status", func() {
		verifier := suite.BuildVerifier()

		// All subtests share the same metadata DB, so clear it before
		// starting to avoid interference from prior subtests.
		suite.Require().NoError(verifier.verificationTaskCollection().Drop(ctx))

		// Seed the gen-1 recheck queue with one doc (simulates a failed comparison).
		suite.Require().NoError(
			verifier.InsertFailedCompareRecheckDocs(
				ctx,
				&tasks.Task{
					PrimaryKey: bson.NewObjectID(),
					QueryFilter: tasks.QueryFilter{
						Namespace: "foo.bar",
					},
				},
				[]bson.RawValue{mbson.ToRawValue("someID")},
				[]int32{100},
				[]bson.DateTime{bson.NewDateTimeFromTime(time.Now())},
			),
		)

		verifier.mux.Lock()
		verifier.generation = 1
		err := verifier.ensureCreateRecheckTaskIfNeeded(ctx)
		verifier.mux.Unlock()
		suite.Require().NoError(err)

		var task tasks.Task
		err = verifier.verificationTaskCollection().FindOne(
			ctx,
			bson.M{"type": tasks.ProcessRecheckQueue},
		).Decode(&task)
		suite.Require().NoError(err, "ProcessRecheckQueue task should have been created")
		suite.Assert().Equal(1, task.Generation)
		suite.Assert().Equal(tasks.Added, task.Status)
	})

	suite.Run("idempotent: calling twice does not create a second task", func() {
		verifier := suite.BuildVerifier()

		// All subtests share the same metadata DB, so clear it before
		// starting to avoid interference from prior subtests.
		suite.Require().NoError(verifier.verificationTaskCollection().Drop(ctx))

		suite.Require().NoError(
			verifier.InsertFailedCompareRecheckDocs(
				ctx,
				&tasks.Task{
					PrimaryKey: bson.NewObjectID(),
					QueryFilter: tasks.QueryFilter{
						Namespace: "foo.bar",
					},
				},
				[]bson.RawValue{mbson.ToRawValue("someID")},
				[]int32{100},
				[]bson.DateTime{bson.NewDateTimeFromTime(time.Now())},
			),
		)

		verifier.mux.Lock()
		verifier.generation = 1
		err := verifier.ensureCreateRecheckTaskIfNeeded(ctx)
		verifier.mux.Unlock()
		suite.Require().NoError(err)

		verifier.mux.Lock()
		err = verifier.ensureCreateRecheckTaskIfNeeded(ctx)
		verifier.mux.Unlock()
		suite.Require().NoError(err)

		count, err := verifier.verificationTaskCollection().CountDocuments(
			ctx,
			bson.M{"type": tasks.ProcessRecheckQueue},
		)
		suite.Require().NoError(err)
		suite.Assert().Equal(int64(1), count, "upsert must not create duplicate tasks")
	})

	suite.Run("existing processing task is reset to added", func() {
		verifier := suite.BuildVerifier()

		// All subtests share the same metadata DB, so clear it before
		// starting to avoid interference from prior subtests.
		suite.Require().NoError(verifier.verificationTaskCollection().Drop(ctx))

		suite.Require().NoError(
			verifier.InsertFailedCompareRecheckDocs(
				ctx,
				&tasks.Task{
					PrimaryKey: bson.NewObjectID(),
					QueryFilter: tasks.QueryFilter{
						Namespace: "foo.bar",
					},
				},
				[]bson.RawValue{mbson.ToRawValue("someID")},
				[]int32{100},
				[]bson.DateTime{bson.NewDateTimeFromTime(time.Now())},
			),
		)

		// Create the task in Processing state first (simulates a resume scenario).
		verifier.mux.Lock()
		verifier.generation = 1

		_, err := verifier.verificationTaskCollection().InsertOne(ctx, tasks.Task{
			PrimaryKey: bson.NewObjectID(),
			Generation: 1,
			Type:       tasks.ProcessRecheckQueue,
			Status:     tasks.Processing,
		})
		suite.Require().NoError(err)

		err = verifier.ensureCreateRecheckTaskIfNeeded(ctx)
		verifier.mux.Unlock()
		suite.Require().NoError(err)

		var task tasks.Task
		err = verifier.verificationTaskCollection().FindOne(
			ctx,
			bson.M{"type": tasks.ProcessRecheckQueue},
		).Decode(&task)
		suite.Require().NoError(err)
		suite.Assert().Equal(tasks.Added, task.Status, "task should be reset to Added")
	})

	for _, finishedStatus := range []tasks.Status{tasks.Completed, tasks.Failed} {
		suite.Run("existing "+string(finishedStatus)+" task's begin_time is preserved", func() {
			verifier := suite.BuildVerifier()
			suite.Require().NoError(verifier.verificationTaskCollection().Drop(ctx))

			suite.Require().NoError(
				verifier.InsertFailedCompareRecheckDocs(
					ctx,
					&tasks.Task{
						PrimaryKey: bson.NewObjectID(),
						QueryFilter: tasks.QueryFilter{
							Namespace: "foo.bar",
						},
					},
					[]bson.RawValue{mbson.ToRawValue("someID")},
					[]int32{100},
					[]bson.DateTime{bson.NewDateTimeFromTime(time.Now())},
				),
			)

			verifier.mux.Lock()
			verifier.generation = 1

			beginTime := bson.NewDateTimeFromTime(time.Now().UTC())
			_, err := verifier.verificationTaskCollection().InsertOne(ctx, bson.M{
				"_id":        bson.NewObjectID(),
				"generation": 1,
				"type":       tasks.ProcessRecheckQueue,
				"status":     finishedStatus,
				"begin_time": beginTime,
			})
			suite.Require().NoError(err)

			err = verifier.ensureCreateRecheckTaskIfNeeded(ctx)
			verifier.mux.Unlock()
			suite.Require().NoError(err)

			var doc bson.M
			err = verifier.verificationTaskCollection().FindOne(
				ctx,
				bson.M{"type": tasks.ProcessRecheckQueue},
			).Decode(&doc)
			suite.Require().NoError(err)
			suite.Assert().Equal(beginTime, doc["begin_time"], "begin_time must not be cleared on a finished task")
		})

		suite.Run("existing "+string(finishedStatus)+" task is left alone", func() {
			verifier := suite.BuildVerifier()

			// All subtests share the same metadata DB, so clear it before
			// starting to avoid interference from prior subtests.
			suite.Require().NoError(verifier.verificationTaskCollection().Drop(ctx))

			suite.Require().NoError(
				verifier.InsertFailedCompareRecheckDocs(
					ctx,
					&tasks.Task{
						PrimaryKey: bson.NewObjectID(),
						QueryFilter: tasks.QueryFilter{
							Namespace: "foo.bar",
						},
					},
					[]bson.RawValue{mbson.ToRawValue("someID")},
					[]int32{100},
					[]bson.DateTime{bson.NewDateTimeFromTime(time.Now())},
				),
			)

			verifier.mux.Lock()
			verifier.generation = 1

			_, err := verifier.verificationTaskCollection().InsertOne(ctx, tasks.Task{
				PrimaryKey: bson.NewObjectID(),
				Generation: 1,
				Type:       tasks.ProcessRecheckQueue,
				Status:     finishedStatus,
			})
			suite.Require().NoError(err)

			err = verifier.ensureCreateRecheckTaskIfNeeded(ctx)
			verifier.mux.Unlock()
			suite.Require().NoError(err)

			var task tasks.Task
			err = verifier.verificationTaskCollection().FindOne(
				ctx,
				bson.M{"type": tasks.ProcessRecheckQueue},
			).Decode(&task)
			suite.Require().NoError(err)
			suite.Assert().Equal(finishedStatus, task.Status, "finished task must not be reset")

			count, err := verifier.verificationTaskCollection().CountDocuments(
				ctx,
				bson.M{"type": tasks.ProcessRecheckQueue},
			)
			suite.Require().NoError(err)
			suite.Assert().Equal(int64(1), count, "must not insert a second task alongside the finished one")
		})
	}
}

// TestTaskPickupOrder verifies that FindNextVerifyTaskAndUpdate picks up
// processRecheckQueue before verifyCollection before verifyDocuments, and
// any other type only after all of those.
// This ordering is critical: processRecheckQueue creates the verifyDocuments
// tasks, so it must run first. verifyCollection re-checks metadata, and its
// results may inform interpretation of document mismatches, so it runs before
// verifyDocuments. Other types (e.g., partitioning) must not take workers
// away from document comparison.
func (suite *IntegrationTestSuite) TestTaskPickupOrder() {
	ctx := suite.Context()

	verifier := suite.BuildVerifier()
	verifier.generation = 1

	tasksColl := verifier.verificationTaskCollection()

	// This sorts before every priority type, so only the separate,
	// lower-priority query can explain its being claimed last.
	const otherType tasks.Type = "aaaNonPriority"

	// Insert one task of each type, all Added at generation 1.
	for _, taskType := range []tasks.Type{
		// Insert in reverse order to ensure the sort, not insertion order,
		// determines pickup.
		otherType,
		tasks.VerifyDocuments,
		tasks.VerifyCollection,
		tasks.ProcessRecheckQueue,
		tasks.Primary,
	} {
		_, err := tasksColl.InsertOne(ctx, tasks.Task{
			PrimaryKey: bson.NewObjectID(),
			Generation: 1,
			Status:     tasks.Added,
			Type:       taskType,
			QueryFilter: tasks.QueryFilter{
				Namespace: "db.coll",
				To:        "db.coll",
			},
		})
		suite.Require().NoError(err)
	}

	for _, expectedType := range []tasks.Type{
		tasks.ProcessRecheckQueue,
		tasks.VerifyCollection,
		tasks.VerifyDocuments,
		otherType,
	} {
		taskOpt, err := verifier.FindNextVerifyTaskAndUpdate(ctx)
		suite.Require().NoError(err)

		task, has := taskOpt.Get()
		suite.Require().True(has, "should find a task")
		suite.Assert().Equal(expectedType, task.Type)
	}

	// Only the primary task should remain, and workers never claim it.
	taskOpt, err := verifier.FindNextVerifyTaskAndUpdate(ctx)
	suite.Require().NoError(err)
	suite.Assert().True(taskOpt.IsNone(), "should not claim the primary task")
}

// TestTaskPickupOrder_PartitionIDRangeLast verifies that workers claim
// partitionIDRange tasks only after every other non-primary task type.
// Partitioning should not take workers away from document comparison;
// it gets workers once they would otherwise be idle.
func (suite *IntegrationTestSuite) TestTaskPickupOrder_PartitionIDRangeLast() {
	ctx := suite.Context()

	// partitionIDRange tasks exist only in generation 0.
	verifier := suite.BuildVerifier()
	suite.Require().Zero(verifier.generation)

	tasksColl := verifier.verificationTaskCollection()

	// Insert partitionIDRange first. It also sorts before every other type,
	// so neither insertion order nor a type sort would claim it last.
	for _, taskType := range mslices.Of(
		tasks.PartitionIDRange,
		tasks.Primary,
		tasks.VerifyDocuments,
		tasks.VerifyCollection,
		tasks.ProcessRecheckQueue,
	) {
		_, err := tasksColl.InsertOne(ctx, tasks.Task{
			PrimaryKey: bson.NewObjectID(),
			Generation: 0,
			Status:     tasks.Added,
			Type:       taskType,
			QueryFilter: tasks.QueryFilter{
				Namespace: "db.coll",
				To:        "db.coll",
			},
		})
		suite.Require().NoError(err)
	}

	var claimed []tasks.Type
	for {
		taskOpt, err := verifier.FindNextVerifyTaskAndUpdate(ctx)
		suite.Require().NoError(err)

		task, has := taskOpt.Get()
		if !has {
			break
		}

		claimed = append(claimed, task.Type)
	}

	suite.Assert().Equal(
		append(slices.Clone(tasks.PriorityTypes), tasks.PartitionIDRange),
		claimed,
		"partitionIDRange should be claimed after all other non-primary types",
	)
}
