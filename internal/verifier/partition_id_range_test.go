package verifier

import (
	"bytes"
	"fmt"
	"strings"
	"time"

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
var (
	maxOID = bson.RawValue{
		Type:  bson.TypeObjectID,
		Value: bytes.Repeat([]byte{0xff}, len(bson.ObjectID{})),
	}
)

// processIDPartitioningTasks processes the given namespace’s pending
// _id-partitioning tasks until none remain.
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

	for _, task := range append(rangeTasks, oidTasks...) {
		suite.Assert().Equal(tasks.Added, task.Status, "task %v status", task.PrimaryKey)
		suite.Assert().Equal(option.Some(collTask.PrimaryKey), task.ParentTaskID, "task %v parent", task.PrimaryKey)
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

	var partitionTaskIDs []bson.ObjectID

	for _, taskType := range mslices.Of(tasks.PartitionIDRange, tasks.PartitionObjectIDs) {
		for _, task := range suite.findTasks(verifier, ns, taskType) {
			suite.Assert().Equal(tasks.Completed, task.Status, "%#q task %v status", taskType, task.PrimaryKey)
			partitionTaskIDs = append(partitionTaskIDs, task.PrimaryKey)
		}
	}

	allPartitions := suite.findTasksByFilter(verifier, docTasksFilter)

	for _, partition := range allPartitions {
		parentTaskID, has := partition.ParentTaskID.Get()

		if suite.Assert().True(has, "partition %v should have a parent", partition.PrimaryKey) {
			suite.Assert().Contains(partitionTaskIDs, parentTaskID, "partition %v's parent should be a partition task", partition.PrimaryKey)
		}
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
			bson.NewObjectID(),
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

func (suite *IntegrationTestSuite) TestPartitionObjectIDs_Resume() {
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
		bson.NewObjectID(),
	)
	suite.Require().NoError(err)

	suite.assertPartitioningResumes(
		verifier,
		rootTask,
		resumeFrom,
		func(task tasks.Task) error {
			return verifier.ProcessPartitionObjectIDsTask(ctx, 0, task)
		},
	)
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
					collTask.PrimaryKey,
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
			collTask.PrimaryKey,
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
