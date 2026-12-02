package verifier

import (
	"bytes"
	"fmt"
	"strings"
	"time"

	"github.com/10gen/migration-verifier/contextplus"
	"github.com/10gen/migration-verifier/internal/logger"
	"github.com/10gen/migration-verifier/internal/partitions"
	"github.com/10gen/migration-verifier/internal/testutil"
	"github.com/10gen/migration-verifier/internal/verifier/tasks"
	"github.com/10gen/migration-verifier/mslices"
	"github.com/mongodb-labs/migration-tools/bsontools"
	"github.com/mongodb-labs/migration-tools/option"
	"github.com/samber/lo"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// maxOID is the highest possible ObjectID, as a RawValue.
var maxOID = bsontools.ToRawValue(maxObjectID)

// processIDPartitioningTasks processes the given namespace’s pending
// _id-partitioning tasks until none remain. (Splits of partitionObjectIDs
// tasks create more such tasks.)
func (suite *IntegrationTestSuite) processIDPartitioningTasks(
	verifier *Verifier,
	namespace string,
) {
	ctx := suite.T().Context()

	for {
		cursor, err := verifier.verificationTaskCollection().Find(
			ctx,
			bson.D{
				{"type", bson.D{{"$in", mslices.Of(tasks.PartitionIDRange, tasks.PartitionObjectIDs)}}},
				{"query_filter.namespace", namespace},
				{"status", tasks.Added},
			},
		)
		suite.Require().NoError(err)

		var pending []tasks.Task
		suite.Require().NoError(cursor.All(ctx, &pending))

		if len(pending) == 0 {
			return
		}

		for _, task := range pending {
			var err error

			switch task.Type {
			case tasks.PartitionIDRange:
				err = verifier.ProcessPartitionIDRangeTask(ctx, 0, task)
			case tasks.PartitionObjectIDs:
				err = verifier.ProcessPartitionObjectIDsTask(ctx, 0, task)
			default:
				suite.FailNow("unexpected task type", "task: %+v", task)
			}

			suite.Require().NoError(err, "must process task %v", task.PrimaryKey)
		}
	}
}

// waitForPartitioningReads waits until partitioning queries, which may read
// from secondaries, see all of the collection’s documents.
func (suite *IntegrationTestSuite) waitForPartitioningReads(
	coll *mongo.Collection,
	docsCount int,
) {
	ctx := suite.T().Context()

	suite.Require().Eventually(
		func() bool {
			count, err := partitions.ForPartitionAggregation(coll).CountDocuments(ctx, bson.D{})
			suite.Require().NoError(err)

			return count == int64(docsCount)
		},
		time.Minute,
		10*time.Millisecond,
		"partitioning reads should see all %d documents",
		docsCount,
	)
}

// findTasks returns the namespace’s tasks of the given type, sorted by
// partition bounds.
func (suite *IntegrationTestSuite) findTasks(
	verifier *Verifier,
	namespace string,
	taskType tasks.Type,
) []tasks.Task {
	return suite.findTasksByFilter(
		verifier,
		bson.D{
			{"type", taskType},
			{"query_filter.namespace", namespace},
		},
	)
}

// findChildPartitionTasks returns the verify-documents tasks that the given
// partitioning task created, sorted by partition bounds.
func (suite *IntegrationTestSuite) findChildPartitionTasks(
	verifier *Verifier,
	parentID bson.ObjectID,
) []tasks.Task {
	return suite.findTasksByFilter(
		verifier,
		bson.D{
			{"type", tasks.VerifyDocuments},
			{"parent_task_id", parentID},
		},
	)
}

func (suite *IntegrationTestSuite) findTasksByFilter(
	verifier *Verifier,
	filter bson.D,
) []tasks.Task {
	ctx := suite.T().Context()

	cursor, err := verifier.verificationTaskCollection().Find(
		ctx,
		filter,
		options.Find().SetSort(bson.D{
			{"query_filter.partition._id.lowerBound", 1},
			{"query_filter.partition.upperBound", 1},
		}),
	)
	suite.Require().NoError(err)

	var found []tasks.Task
	suite.Require().NoError(cursor.All(ctx, &found))

	return found
}

func (suite *IntegrationTestSuite) TestIDPartitioning_MixedIDTypes() {
	ctx := suite.T().Context()

	verifier := suite.BuildVerifier()
	if !verifier.srcHasSampleRate() {
		suite.T().Skip("Need a source version with $sampleRate.")
	}

	verifier.SetPartitioningScheme(partitions.SchemeID)

	dbName := suite.DBNameForTest()
	collName := "coll"
	ns := dbName + "." + collName
	coll := suite.srcMongoClient.Database(dbName).Collection(collName)

	// These _id types sort before, within, and after the ObjectID range.
	var docs []any
	for i := range 300 {
		payload := testutil.RandomString(100)

		docs = append(
			docs,
			bson.D{{"_id", i}, {"payload", payload}},
			bson.D{{"_id", fmt.Sprintf("str%04d", i)}, {"payload", payload}},
			bson.D{{"_id", bson.NewObjectID()}, {"payload", payload}},
			bson.D{{"_id", bson.NewDateTimeFromTime(time.UnixMilli(int64(i)))}, {"payload", payload}},
		)
	}

	_, err := coll.InsertMany(ctx, docs)
	suite.Require().NoError(err)
	suite.waitForPartitioningReads(coll, len(docs))

	verifier.partitionSizeInBytes = 10_000

	// Only _id partitioning creates partitionIDRange tasks.
	verifier.SetPartitioningScheme(partitions.SchemeID)

	collBytes, docsCount, err := partitions.GetSizeAndDocumentCount(
		ctx,
		logger.NewDebugLogger(),
		coll,
	)
	suite.Require().NoError(err)

	collTask := &tasks.Task{
		PrimaryKey: bson.NewObjectID(),
		Type:       tasks.VerifyCollection,
		QueryFilter: tasks.QueryFilter{
			Namespace: ns,
		},
	}

	greatestOID := lo.MaxBy(
		lo.FilterMap(
			docs,
			func(doc any, _ int) (bson.ObjectID, bool) {
				oid, ok := doc.(bson.D)[0].Value.(bson.ObjectID)
				return oid, ok
			},
		),
		func(a, b bson.ObjectID) bool { return bytes.Compare(a[:], b[:]) > 0 },
	)

	suite.Require().NoError(
		verifier.partitionCollection(ctx, collTask, 0, collBytes, docsCount),
	)

	// Retrying the collection task should create no more partitioning
	// tasks, even if the source’s greatest ObjectID changes in between.
	newDoc := bson.D{{"_id", bson.NewObjectID()}, {"payload", "new"}}
	_, err = coll.InsertOne(ctx, newDoc)
	suite.Require().NoError(err)
	docs = append(docs, newDoc)
	suite.waitForPartitioningReads(coll, len(docs))

	suite.Require().NoError(
		verifier.partitionCollection(ctx, collTask, 0, collBytes, docsCount),
	)

	assertBounds := func(task tasks.Task, lower, upper bson.RawValue) {
		suite.Assert().Equal(
			[2]bson.RawValue{lower, upper},
			[2]bson.RawValue{task.QueryFilter.Partition.Key.Lower, task.QueryFilter.Partition.Upper},
			"%#q task %v’s bounds",
			task.Type,
			task.PrimaryKey,
		)
	}

	rangeTasks := suite.findTasks(verifier, ns, tasks.PartitionIDRange)
	suite.Require().Len(rangeTasks, 2, "range tasks")
	assertBounds(rangeTasks[0], minKey, minOID)
	assertBounds(rangeTasks[1], bsontools.ToRawValue(greatestOID), maxKey)

	oidTasks := suite.findTasks(verifier, ns, tasks.PartitionObjectIDs)
	suite.Require().Len(oidTasks, 1, "ObjectID tasks")
	assertBounds(oidTasks[0], minOID, bsontools.ToRawValue(greatestOID))
	suite.Assert().True(oidTasks[0].ParentTaskID.IsNone(), "root ObjectID task should have no parent")

	for _, task := range append(rangeTasks, oidTasks...) {
		suite.Assert().Equal(tasks.Added, task.Status, "task %v status", task.PrimaryKey)
	}

	docTasksFilter := bson.D{
		{"type", tasks.VerifyDocuments},
		{"query_filter.namespace", ns},
	}

	suite.Require().Empty(
		suite.findTasksByFilter(verifier, docTasksFilter),
		"collection task should create no document tasks directly",
	)

	suite.processIDPartitioningTasks(verifier, ns)

	for _, taskType := range mslices.Of(tasks.PartitionIDRange, tasks.PartitionObjectIDs) {
		for _, task := range suite.findTasks(verifier, ns, taskType) {
			suite.Assert().Equal(tasks.Completed, task.Status, "%#q task %v status", taskType, task.PrimaryKey)
		}
	}

	allPartitions := suite.findTasksByFilter(verifier, docTasksFilter)

	for _, partition := range allPartitions {
		suite.Assert().True(partition.ParentTaskID.IsSome(), "partition %v should have a parent", partition.PrimaryKey)
	}

	suite.assertTiling(allPartitions, minKey, maxKey)

	suite.Assert().Greater(len(allPartitions), 3, "should create multiple partitions")

	suite.assertPartitionsCoverDocs(verifier, allPartitions, len(docs))
}

func (suite *IntegrationTestSuite) TestIDPartitioning_NoObjectIDs() {
	ctx := suite.T().Context()

	verifier := suite.BuildVerifier()
	if !verifier.srcHasSampleRate() {
		suite.T().Skip("Need a source version with $sampleRate.")
	}

	verifier.SetPartitioningScheme(partitions.SchemeID)

	dbName := suite.DBNameForTest()
	collName := "coll"
	ns := dbName + "." + collName
	coll := suite.srcMongoClient.Database(dbName).Collection(collName)

	// These _id types sort before and after the ObjectID range.
	var docs []any
	for i := range 300 {
		payload := testutil.RandomString(100)

		docs = append(
			docs,
			bson.D{{"_id", i}, {"payload", payload}},
			bson.D{{"_id", bson.NewDateTimeFromTime(time.UnixMilli(int64(i)))}, {"payload", payload}},
		)
	}

	_, err := coll.InsertMany(ctx, docs)
	suite.Require().NoError(err)
	suite.waitForPartitioningReads(coll, len(docs))

	verifier.partitionSizeInBytes = 10_000

	collBytes, docsCount, err := partitions.GetSizeAndDocumentCount(
		ctx,
		logger.NewDebugLogger(),
		coll,
	)
	suite.Require().NoError(err)

	collTask := &tasks.Task{
		PrimaryKey: bson.NewObjectID(),
		Type:       tasks.VerifyCollection,
		QueryFilter: tasks.QueryFilter{
			Namespace: ns,
		},
	}

	suite.Require().NoError(
		verifier.partitionCollection(ctx, collTask, 0, collBytes, docsCount),
	)

	// The ObjectID range is empty, so the range above it starts at the
	// lowest possible ObjectID.
	rangeTasks := suite.findTasks(verifier, ns, tasks.PartitionIDRange)
	suite.Require().Len(rangeTasks, 2, "range tasks")
	suite.Assert().Equal(minOID, rangeTasks[1].QueryFilter.Partition.Key.Lower, "upper range’s lower bound")

	oidTasks := suite.findTasks(verifier, ns, tasks.PartitionObjectIDs)
	suite.Require().Len(oidTasks, 1, "ObjectID tasks")
	suite.Assert().Equal(minOID, oidTasks[0].QueryFilter.Partition.Upper, "ObjectID task’s upper bound")

	suite.processIDPartitioningTasks(verifier, ns)

	suite.Assert().Empty(
		suite.findChildPartitionTasks(verifier, oidTasks[0].PrimaryKey),
		"empty ObjectID range should get no partitions",
	)

	allPartitions := suite.findTasksByFilter(
		verifier,
		bson.D{
			{"type", tasks.VerifyDocuments},
			{"query_filter.namespace", ns},
		},
	)

	suite.assertTiling(allPartitions, minKey, maxKey)
	suite.assertPartitionsCoverDocs(verifier, allPartitions, len(docs))
}

func (suite *IntegrationTestSuite) TestPartitionIDRange_Resume() {
	ctx := suite.T().Context()

	verifier := suite.BuildVerifier()
	if !verifier.srcHasSampleRate() {
		suite.T().Skip("Need a source version with $sampleRate.")
	}

	verifier.SetPartitioningScheme(partitions.SchemeID)

	dbName := suite.DBNameForTest()
	collName := "coll"
	ns := dbName + "." + collName
	coll := suite.srcMongoClient.Database(dbName).Collection(collName)

	// Integers sort before ObjectIDs, so they’re in the first non-ObjectID
	// range.
	ids := lo.Range(1_000)

	_, err := coll.InsertMany(
		ctx,
		lo.Map(
			ids,
			func(id int, _ int) any {
				return bson.D{{"_id", id}, {"payload", testutil.RandomString(100)}}
			},
		),
	)
	suite.Require().NoError(err)
	suite.waitForPartitioningReads(coll, len(ids))

	verifier.partitionSizeInBytes = 10_000

	idRange := [2]bson.RawValue{minKey, minOID}
	resumeFrom := bsontools.ToRawValue(int32(ids[len(ids)/2]))

	suite.Require().NoError(
		verifier.ensurePartitionIDRangeTask(
			ctx,
			&partitions.Partition{
				Key: partitions.PartitionKey{Lower: idRange[0]},
				Ns: &partitions.Namespace{
					DB:   dbName,
					Coll: collName,
				},
				Upper: idRange[1],
			},
			nil,
			ns,
		),
	)

	rangeTasks := suite.findTasks(verifier, ns, tasks.PartitionIDRange)
	suite.Require().Len(rangeTasks, 1)
	rangeTask := rangeTasks[0]

	suite.assertPartitioningResumes(
		verifier,
		rangeTask,
		resumeFrom,
		func(task tasks.Task) error {
			return verifier.ProcessPartitionIDRangeTask(ctx, 0, task)
		},
	)
}

// TestPartitionObjectIDs_Restart checks that a partitionObjectIDs task that
// restarts partitions its whole range again.
func (suite *IntegrationTestSuite) TestPartitionObjectIDs_Restart() {
	ctx := suite.T().Context()

	verifier := suite.BuildVerifier()
	if !verifier.srcHasSampleRate() {
		suite.T().Skip("Need a source version with $sampleRate.")
	}

	verifier.SetPartitioningScheme(partitions.SchemeID)

	dbName := suite.DBNameForTest()
	collName := "coll"
	ns := dbName + "." + collName
	coll := suite.srcMongoClient.Database(dbName).Collection(collName)

	ids := lo.RepeatBy(1_000, func(_ int) bson.ObjectID { return bson.NewObjectID() })

	_, err := coll.InsertMany(
		ctx,
		lo.Map(
			ids,
			func(id bson.ObjectID, _ int) any {
				return bson.D{{"_id", id}, {"payload", testutil.RandomString(100)}}
			},
		),
	)
	suite.Require().NoError(err)
	suite.waitForPartitioningReads(coll, len(ids))

	verifier.partitionSizeInBytes = 10_000

	resumeFrom := bsontools.ToRawValue(ids[len(ids)/2])

	rootTask, err := verifier.ensurePartitionObjectIDsTask(
		ctx,
		&partitions.Partition{
			Key: partitions.PartitionKey{Lower: minOID},
			Ns: &partitions.Namespace{
				DB:   dbName,
				Coll: collName,
			},
			Upper: maxOID,
		},
		nil,
		ns,
		option.None[bson.ObjectID](),
	)
	suite.Require().NoError(err)

	// Simulate an interrupted attempt that created a single partition.
	stale, err := verifier.insertPartitionVerificationTask(
		ctx,
		&partitions.Partition{
			Key:   rootTask.QueryFilter.Partition.Key,
			Ns:    rootTask.QueryFilter.Partition.Ns,
			Upper: resumeFrom,
		},
		nil,
		ns,
		option.Some(rootTask.PrimaryKey),
	)
	suite.Require().NoError(err)

	suite.Require().NoError(verifier.ProcessPartitionObjectIDsTask(ctx, 0, rootTask))

	updated := suite.findTasksByFilter(verifier, bson.D{{"_id", rootTask.PrimaryKey}})
	suite.Require().Len(updated, 1)
	suite.Assert().Equal(tasks.Completed, updated[0].Status)

	suite.Assert().Len(
		suite.findTasks(verifier, ns, tasks.PartitionObjectIDs),
		1,
		"too few partitions to split",
	)

	// The prior attempt’s partition remains, and the new attempt’s
	// partitions tile the whole range.
	children := suite.findChildPartitionTasks(verifier, rootTask.PrimaryKey)

	fresh := lo.Reject(
		children,
		func(t tasks.Task, _ int) bool { return t.PrimaryKey == stale.PrimaryKey },
	)
	suite.Require().Len(fresh, len(children)-1, "prior attempt’s partition should remain")
	suite.Require().GreaterOrEqual(len(fresh), 2, "should create multiple partitions")

	suite.assertTiling(fresh, minOID, maxOID)
	suite.assertPartitionsCoverDocs(verifier, fresh, len(ids))
}

// assertPartitioningResumes simulates an interrupted attempt to process the
// given partitioning task: one that created a single partition, ending at
// resumeFrom. It then processes the task and asserts that partitioning
// resumed from there.
func (suite *IntegrationTestSuite) assertPartitioningResumes(
	verifier *Verifier,
	task tasks.Task,
	resumeFrom bson.RawValue,
	process func(tasks.Task) error,
) {
	ctx := suite.T().Context()

	partition := task.QueryFilter.Partition

	_, err := verifier.insertPartitionVerificationTask(
		ctx,
		&partitions.Partition{
			Key:   partition.Key,
			Ns:    partition.Ns,
			Upper: resumeFrom,
		},
		nil,
		task.QueryFilter.Namespace,
		option.Some(task.PrimaryKey),
	)
	suite.Require().NoError(err)

	suite.Require().NoError(process(task))

	updated := suite.findTasksByFilter(verifier, bson.D{{"_id", task.PrimaryKey}})
	suite.Require().Len(updated, 1)
	suite.Assert().Equal(tasks.Completed, updated[0].Status)

	children := suite.findChildPartitionTasks(verifier, task.PrimaryKey)
	suite.Require().GreaterOrEqual(len(children), 2, "should resume, creating more partitions")
	suite.assertTiling(children, partition.Key.Lower, partition.Upper)

	// Partitioning should resume where the prior attempt left off.
	suite.Assert().Equal(resumeFrom, children[0].QueryFilter.Partition.Upper)
	suite.Assert().Equal(resumeFrom, children[1].QueryFilter.Partition.Key.Lower)

	// Processing the completed task again (e.g., if the task’s status
	// update failed) should create no more partitions.
	suite.Require().NoError(process(updated[0]))
	suite.Assert().Len(
		suite.findChildPartitionTasks(verifier, task.PrimaryKey),
		len(children),
		"reprocessing a finished task should add no partitions",
	)
}

func (suite *IntegrationTestSuite) TestPartitionObjectIDs_Split() {
	ctx := suite.T().Context()

	verifier := suite.BuildVerifier()
	if !verifier.srcHasSampleRate() {
		suite.T().Skip("Need a source version with $sampleRate.")
	}

	verifier.SetPartitioningScheme(partitions.SchemeID)

	dbName := suite.DBNameForTest()
	collName := "coll"
	ns := dbName + "." + collName
	coll := suite.srcMongoClient.Database(dbName).Collection(collName)

	ids := lo.RepeatBy(5_000, func(_ int) bson.ObjectID { return bson.NewObjectID() })

	_, err := coll.InsertMany(
		ctx,
		lo.Map(
			ids,
			func(id bson.ObjectID, _ int) any {
				return bson.D{{"_id", id}, {"payload", testutil.RandomString(100)}}
			},
		),
	)
	suite.Require().NoError(err)
	suite.waitForPartitioningReads(coll, len(ids))

	// This yields roughly 300 partitions. Checking for splits every 5
	// partitions ensures that tasks split repeatedly.
	verifier.partitionSizeInBytes = 2_000
	verifier.objectIDSplitCheckInterval = 5

	// As createIDPartitioningTasks does, end the range at the greatest
	// existing ObjectID.
	greatestOID, err := verifier.findGreatestObjectID(ctx, coll)
	suite.Require().NoError(err)
	rangeUpper := bsontools.ToRawValue(greatestOID.MustGet())

	_, err = verifier.ensurePartitionObjectIDsTask(
		ctx,
		&partitions.Partition{
			Key: partitions.PartitionKey{Lower: minOID},
			Ns: &partitions.Namespace{
				DB:   dbName,
				Coll: collName,
			},
			Upper: rangeUpper,
		},
		nil,
		ns,
		option.None[bson.ObjectID](),
	)
	suite.Require().NoError(err)

	suite.processIDPartitioningTasks(verifier, ns)

	oidTasks := suite.findTasks(verifier, ns, tasks.PartitionObjectIDs)
	suite.Require().Greater(len(oidTasks), 1, "should split")

	var oidPartitions []tasks.Task

	for _, task := range oidTasks {
		suite.Assert().Equal(tasks.Completed, task.Status, "task %v status", task.PrimaryKey)

		children := suite.findChildPartitionTasks(verifier, task.PrimaryKey)

		splitChildren := suite.findTasksByFilter(
			verifier,
			bson.D{
				{"type", tasks.PartitionObjectIDs},
				{"parent_task_id", task.PrimaryKey},
			},
		)

		// A task that split creates partitions up to its split point, and
		// its child tasks cover the rest.
		if len(splitChildren) > 0 {
			if suite.Assert().Len(splitChildren, 2, "task %v’s split tasks", task.PrimaryKey) {
				splitFrom := splitChildren[0].QueryFilter.Partition.Key.Lower

				suite.assertTiling(children, task.QueryFilter.Partition.Key.Lower, splitFrom)

				suite.Assert().Equal(
					splitChildren[0].QueryFilter.Partition.Upper,
					splitChildren[1].QueryFilter.Partition.Key.Lower,
					"task %v’s split tasks should share a boundary",
					task.PrimaryKey,
				)
				suite.Assert().Equal(task.QueryFilter.Partition.Upper, splitChildren[1].QueryFilter.Partition.Upper)
			}
		} else {
			suite.assertTiling(
				children,
				task.QueryFilter.Partition.Key.Lower,
				task.QueryFilter.Partition.Upper,
			)
		}

		oidPartitions = append(oidPartitions, children...)
	}

	// Together, the tasks’ partitions should tile the entire ObjectID range.
	oidPartitions = suite.findTasksByFilter(
		verifier,
		bson.D{
			{"_id", bson.D{{"$in", lo.Map(
				oidPartitions,
				func(t tasks.Task, _ int) bson.ObjectID { return t.PrimaryKey },
			)}}},
		},
	)

	suite.assertTiling(oidPartitions, minOID, rangeUpper)
	suite.assertPartitionsCoverDocs(verifier, oidPartitions, len(ids))
}

// TestPartitionObjectIDs_InterruptAndResume checks that parallel ObjectID
// partitioning, even across a verifier restart, yields partitions that cover
// every document. (A restart may duplicate some partitions.)
func (suite *IntegrationTestSuite) TestPartitionObjectIDs_InterruptAndResume() {
	ctx := suite.T().Context()

	if !suite.BuildVerifier().srcHasSampleRate() {
		suite.T().Skip("Need a source version with $sampleRate.")
	}

	dbName := suite.DBNameForTest()
	collName := "coll"
	ns := dbName + "." + collName

	var docs []any
	payload := testutil.RandomString(200)

	// ObjectIDs spread unevenly over time, so that splits see skewed ranges.
	base := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range 30_000 {
		ts := base.Add(time.Duration(i*i) * time.Second)
		docs = append(docs, bson.D{{"_id", bson.NewObjectIDFromTimestamp(ts)}, {"p", payload}})
	}

	// Non-ObjectID _ids, sorting both before and after ObjectIDs.
	for i := range 50 {
		docs = append(
			docs,
			bson.D{{"_id", i}, {"p", payload}},
			bson.D{{"_id", fmt.Sprintf("str%04d", i)}, {"p", payload}},
			bson.D{{"_id", base.AddDate(0, 0, i)}, {"p", payload}},
		)
	}

	for _, client := range mslices.Of(suite.srcMongoClient, suite.dstMongoClient) {
		_, err := client.Database(dbName).Collection(collName).InsertMany(ctx, docs)
		suite.Require().NoError(err)
	}

	suite.waitForPartitioningReads(suite.srcMongoClient.Database(dbName).Collection(collName), len(docs))

	build := func() *Verifier {
		verifier := suite.BuildVerifier()
		verifier.SetPartitioningScheme(partitions.SchemeID)
		suite.Require().NoError(verifier.SetNumWorkers(8))
		verifier.SetSrcNamespaces(mslices.Of(ns))
		verifier.SetDstNamespaces(mslices.Of(ns))
		verifier.SetNamespaceMap()

		// This yields roughly 25 documents per partition, i.e., about
		// 1,200 partitions.
		verifier.partitionSizeInBytes = 6_000

		return verifier
	}

	docTasksFilter := bson.D{
		{"generation", 0},
		{"type", tasks.VerifyDocuments},
	}

	// First run: interrupt partway through partitioning.
	{
		verifier := build()
		runCtx, cancel := contextplus.WithCancelCause(ctx)

		runner := RunVerifierCheck(runCtx, suite.T(), verifier)

		suite.Require().Eventually(
			func() bool {
				count, err := verifier.verificationTaskCollection().CountDocuments(ctx, docTasksFilter)
				suite.Require().NoError(err)

				return count >= 300
			},
			time.Minute,
			10*time.Millisecond,
			"verifier should create partitions",
		)

		cancel(fmt.Errorf("interrupting verifier run"))
		_ = runner.Await()
	}

	// The second run resumes and finishes generation 0.
	verifier := build()
	runner := RunVerifierCheck(ctx, suite.T(), verifier)
	suite.Require().NoError(runner.AwaitGenerationEnd())

	splitTasks := suite.findTasksByFilter(
		verifier,
		bson.D{
			{"type", tasks.PartitionObjectIDs},
			{"parent_task_id", bson.D{{"$exists", true}}},
		},
	)
	suite.Assert().NotEmpty(splitTasks, "ObjectID partitioning should split")

	partitionTasks := suite.findTasksByFilter(verifier, docTasksFilter)

	suite.assertPartitionsCoverDocs(verifier, partitionTasks, len(docs))

	for _, task := range partitionTasks {
		suite.Assert().Equal(
			tasks.Completed,
			task.Status,
			"partition %v to %v",
			task.QueryFilter.Partition.Key.Lower,
			task.QueryFilter.Partition.Upper,
		)
	}
}

func (suite *IntegrationTestSuite) TestPartitionObjectIDs_FinishInterruptedSplit() {
	ctx := suite.T().Context()

	verifier := suite.BuildVerifier()
	verifier.SetPartitioningScheme(partitions.SchemeID)

	dbName := suite.DBNameForTest()
	collName := "coll"
	ns := dbName + "." + collName

	namespace := &partitions.Namespace{
		DB:   dbName,
		Coll: collName,
	}

	root, err := verifier.ensurePartitionObjectIDsTask(
		ctx,
		&partitions.Partition{
			Key:   partitions.PartitionKey{Lower: minOID},
			Ns:    namespace,
			Upper: maxOID,
		},
		nil,
		ns,
		option.None[bson.ObjectID](),
	)
	suite.Require().NoError(err)

	split := objectIDSplit{
		from: bson.NewObjectIDFromTimestamp(time.Unix(1_000, 0)),
		mid:  bson.NewObjectIDFromTimestamp(time.Unix(2_000, 0)),
	}

	// Simulate a prior attempt that split but created only one of its two
	// child tasks.
	_, err = verifier.ensurePartitionObjectIDsTask(
		ctx,
		&partitions.Partition{
			Key:   partitions.PartitionKey{Lower: bsontools.ToRawValue(split.from)},
			Ns:    namespace,
			Upper: bsontools.ToRawValue(split.mid),
		},
		nil,
		ns,
		option.Some(root.PrimaryKey),
	)
	suite.Require().NoError(err)

	childrenFilter := bson.D{
		{"type", tasks.PartitionObjectIDs},
		{"parent_task_id", root.PrimaryKey},
	}

	// Processing the task twice ensures that finishing a split is
	// idempotent.
	for range 2 {
		updated := suite.findTasksByFilter(verifier, bson.D{{"_id", root.PrimaryKey}})
		suite.Require().Len(updated, 1)

		suite.Require().NoError(verifier.ProcessPartitionObjectIDsTask(ctx, 0, updated[0]))

		children := suite.findTasksByFilter(verifier, childrenFilter)
		suite.Require().Len(children, 2, "split should create 2 tasks")

		suite.Assert().Equal(
			mslices.Of(
				[2]bson.RawValue{bsontools.ToRawValue(split.from), bsontools.ToRawValue(split.mid)},
				[2]bson.RawValue{bsontools.ToRawValue(split.mid), maxOID},
			),
			lo.Map(
				children,
				func(t tasks.Task, _ int) [2]bson.RawValue {
					return [2]bson.RawValue{t.QueryFilter.Partition.Key.Lower, t.QueryFilter.Partition.Upper}
				},
			),
			"split tasks’ ranges",
		)
	}

	updated := suite.findTasksByFilter(verifier, bson.D{{"_id", root.PrimaryKey}})
	suite.Require().Len(updated, 1)
	suite.Assert().Equal(tasks.Completed, updated[0].Status)

	suite.Assert().Empty(
		suite.findChildPartitionTasks(verifier, root.PrimaryKey),
		"a task that already split shouldn’t partition",
	)
}

func (suite *IntegrationTestSuite) TestIDPartitioning_Reset() {
	ctx := suite.T().Context()

	verifier := suite.BuildVerifier()
	verifier.SetPartitioningScheme(partitions.SchemeID)

	created, err := verifier.CreatePrimaryTaskIfNeeded(ctx)
	suite.Require().NoError(err)
	suite.Require().True(created)
	suite.Require().NoError(verifier.UpdatePrimaryTaskComplete(ctx))

	// ns1’s collection task is in progress. ns2’s is done, but some of its
	// partitioning tasks are in progress.
	ns1 := mslices.Of("foo", "bar")
	ns2 := mslices.Of("qux", "quux")

	taskColl := verifier.verificationTaskCollection()

	for _, ns := range mslices.Of(ns1, ns2) {
		fullNs := ns[0] + "." + ns[1]
		namespace := &partitions.Namespace{DB: ns[0], Coll: ns[1]}

		collTask, err := verifier.InsertCollectionVerificationTask(ctx, fullNs)
		suite.Require().NoError(err)

		collTask.Status = lo.Ternary(fullNs == "foo.bar", tasks.Processing, tasks.Completed)
		suite.Require().NoError(verifier.UpdateVerificationTask(ctx, collTask))

		for _, idRange := range mslices.Of([2]bson.RawValue{minKey, minOID}, [2]bson.RawValue{maxOID, maxKey}) {
			suite.Require().NoError(
				verifier.ensurePartitionIDRangeTask(
					ctx,
					&partitions.Partition{
						Key:   partitions.PartitionKey{Lower: idRange[0]},
						Ns:    namespace,
						Upper: idRange[1],
					},
					nil,
					fullNs,
				),
			)
		}

		_, err = verifier.ensurePartitionObjectIDsTask(
			ctx,
			&partitions.Partition{
				Key:   partitions.PartitionKey{Lower: minOID},
				Ns:    namespace,
				Upper: maxOID,
			},
			nil,
			fullNs,
			option.None[bson.ObjectID](),
		)
		suite.Require().NoError(err)

		partitioningTasks := append(
			suite.findTasks(verifier, fullNs, tasks.PartitionIDRange),
			suite.findTasks(verifier, fullNs, tasks.PartitionObjectIDs)...,
		)
		suite.Require().Len(partitioningTasks, 3)

		statuses := mslices.Of(tasks.Completed, tasks.Added, tasks.Processing)

		for i, status := range statuses {
			_, err := taskColl.UpdateOne(
				ctx,
				bson.D{{"_id", partitioningTasks[i].PrimaryKey}},
				bson.D{{"$set", bson.D{{"status", status}}}},
			)
			suite.Require().NoError(err)

			if status == tasks.Added {
				continue
			}

			_, err = verifier.insertPartitionVerificationTask(
				ctx,
				&partitions.Partition{
					Key:   partitions.PartitionKey{Lower: partitioningTasks[i].QueryFilter.Partition.Key.Lower},
					Ns:    namespace,
					Upper: partitioningTasks[i].QueryFilter.Partition.Upper,
				},
				nil,
				fullNs,
				option.Some(partitioningTasks[i].PrimaryKey),
			)
			suite.Require().NoError(err)
		}
	}

	suite.Require().NoError(verifier.ResetInProgressTasks(ctx))

	countTasks := func(fullNs string, taskType tasks.Type) int64 {
		count, err := taskColl.CountDocuments(
			ctx,
			bson.D{
				{"type", taskType},
				{"query_filter.namespace", fullNs},
			},
		)
		suite.Require().NoError(err)

		return count
	}

	// Resetting ns1’s collection task should remove all of its
	// partitioning, including the partitioning tasks.
	for _, taskType := range mslices.Of(tasks.PartitionIDRange, tasks.PartitionObjectIDs, tasks.VerifyDocuments) {
		suite.Assert().Zero(countTasks("foo.bar", taskType), "ns1 %#q tasks", taskType)
	}

	// ns2’s in-progress ObjectID task should be reset but keep its
	// partitions so that it can resume.
	rangeTasks := suite.findTasks(verifier, "qux.quux", tasks.PartitionIDRange)
	suite.Assert().Equal(
		mslices.Of(tasks.Completed, tasks.Added),
		lo.Map(rangeTasks, func(t tasks.Task, _ int) tasks.Status { return t.Status }),
		"ns2 range task statuses",
	)

	oidTasks := suite.findTasks(verifier, "qux.quux", tasks.PartitionObjectIDs)
	if suite.Assert().Len(oidTasks, 1) {
		suite.Assert().Equal(tasks.Added, oidTasks[0].Status, "ns2 ObjectID task status")
	}

	suite.Assert().EqualValues(2, countTasks("qux.quux", tasks.VerifyDocuments), "ns2 document tasks")
}

// assertTiling asserts that the given partitions, sorted by bounds, exactly
// span [lower, upper]: each starts where its predecessor ends.
func (suite *IntegrationTestSuite) assertTiling(
	partitionTasks []tasks.Task,
	lower, upper bson.RawValue,
) {
	suite.Require().NotEmpty(partitionTasks, "need partitions")

	suite.Assert().Equal(
		lower,
		partitionTasks[0].QueryFilter.Partition.Key.Lower,
		"first partition should start at range’s lower bound",
	)

	suite.Assert().Equal(
		upper,
		partitionTasks[len(partitionTasks)-1].QueryFilter.Partition.Upper,
		"last partition should end at range’s upper bound",
	)

	for i := 1; i < len(partitionTasks); i++ {
		suite.Assert().Equal(
			partitionTasks[i-1].QueryFilter.Partition.Upper,
			partitionTasks[i].QueryFilter.Partition.Key.Lower,
			"partition %d should start where its predecessor ends",
			i,
		)
	}
}

// assertPartitionsCoverDocs asserts that the given partitions, together,
// contain the given number of distinct documents.
func (suite *IntegrationTestSuite) assertPartitionsCoverDocs(
	verifier *Verifier,
	partitionTasks []tasks.Task,
	docsCount int,
) {
	foundIDs := map[string]struct{}{}
	for _, task := range partitionTasks {
		for _, id := range suite.findIDsInPartition(verifier, task.QueryFilter.Partition) {
			foundIDs[string(id.Type)+string(id.Value)] = struct{}{}
		}
	}

	suite.Assert().Len(foundIDs, docsCount, "partitions should cover all documents")
}

func (suite *IntegrationTestSuite) findIDsInPartition(
	verifier *Verifier,
	partition *partitions.Partition,
) []bson.RawValue {
	ctx := suite.T().Context()

	predicates, err := partitions.FilterIdBounds(
		verifier.srcClusterInfo,
		partition.Key.Lower,
		partition.Upper,
	)
	suite.Require().NoError(err)

	cursor, err := suite.srcMongoClient.
		Database(partition.Ns.DB).
		Collection(partition.Ns.Coll).
		Find(
			ctx,
			bson.D{{"$and", predicates}},
			options.Find().SetProjection(bson.D{{"_id", 1}}),
		)
	suite.Require().NoError(err)

	var docs []bson.Raw
	suite.Require().NoError(cursor.All(ctx, &docs))

	return lo.Map(
		docs,
		func(doc bson.Raw, _ int) bson.RawValue {
			return doc.Lookup("_id")
		},
	)
}

// TestPartitionIDRange_SummaryIncomplete verifies that the document-mismatch
// report treats unfinished partitionIDRange tasks as incomplete
// verification, even when every document task so far has completed.
func (suite *IntegrationTestSuite) TestPartitionIDRange_SummaryIncomplete() {
	ctx := suite.T().Context()

	verifier := suite.BuildVerifier()
	verifier.SetPartitioningScheme(partitions.SchemeID)
	tasksColl := verifier.verificationTaskCollection()

	insertTask := func(taskType tasks.Type, status tasks.Status) bson.ObjectID {
		id := bson.NewObjectID()

		_, err := tasksColl.InsertOne(ctx, tasks.Task{
			PrimaryKey: id,
			Generation: 0,
			Status:     status,
			Type:       taskType,
			QueryFilter: tasks.QueryFilter{
				Namespace: "db.coll",
				To:        "db.coll",
			},
		})
		suite.Require().NoError(err)

		return id
	}

	insertTask(tasks.VerifyDocuments, tasks.Completed)
	rangeTaskID := insertTask(tasks.PartitionIDRange, tasks.Processing)

	_, anyIncomplete, err := verifier.reportDocumentMismatches(ctx, &strings.Builder{})
	suite.Require().NoError(err)
	suite.Assert().True(anyIncomplete, "unfinished partitioning means incomplete verification")

	_, err = tasksColl.UpdateOne(
		ctx,
		bson.D{{"_id", rangeTaskID}},
		bson.D{{"$set", bson.D{{"status", tasks.Completed}}}},
	)
	suite.Require().NoError(err)

	_, anyIncomplete, err = verifier.reportDocumentMismatches(ctx, &strings.Builder{})
	suite.Require().NoError(err)
	suite.Assert().False(anyIncomplete, "verification is complete once partitioning finishes")
}
