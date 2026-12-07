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
	"github.com/10gen/migration-verifier/internal/util"
	"github.com/10gen/migration-verifier/internal/verifier/tasks"
	"github.com/10gen/migration-verifier/mslices"
	"github.com/mongodb-labs/migration-tools/bsontools"
	"github.com/mongodb-labs/migration-tools/option"
	"github.com/samber/lo"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"
)

// maxOID is the highest possible ObjectID.
var maxOID = bson.RawValue{
	Type:  bson.TypeObjectID,
	Value: bytes.Repeat([]byte{0xff}, len(bson.NilObjectID)),
}

// processPartitionIDRangeTasks processes the given namespace’s pending
// partitionIDRange tasks until none remain. (Splits create more such tasks.)
// It returns all of the namespace’s partitionIDRange tasks, sorted by lower
// bound.
func (suite *IntegrationTestSuite) processPartitionIDRangeTasks(
	verifier *Verifier,
	namespace string,
) []tasks.Task {
	ctx := suite.T().Context()

	for {
		pending := suite.findTasksByFilter(
			verifier,
			bson.D{
				{"type", tasks.PartitionIDRange},
				{"query_filter.namespace", namespace},
				{"status", tasks.Added},
			},
		)

		if len(pending) == 0 {
			break
		}

		for _, task := range pending {
			suite.Require().NoError(
				verifier.ProcessPartitionIDRangeTask(ctx, 0, task),
				"must process task %v",
				task.PrimaryKey,
			)
		}
	}

	return suite.findPartitionIDRangeTasks(verifier, namespace)
}

// findTasksByFilter returns the tasks that match the given filter, sorted by
// partition bounds.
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

// waitForPartitioningReads waits until partitioning queries, which may read
// from secondaries, see all of the collection’s documents.
//
// Successive partitioning queries may read from different secondaries, so
// this waits for every member that holds the collection. To do that, it
// writes to another collection in the same database with a write concern
// that requires every such member. Replication is in order, so once every
// member has that write, every member also has the collection’s documents.
//
// NB: This assumes that the collection is unsharded.
func (suite *IntegrationTestSuite) waitForPartitioningReads(
	coll *mongo.Collection,
	docsCount int,
) {
	ctx, cancel := contextplus.WithTimeoutCause(
		suite.T().Context(),
		time.Minute,
		fmt.Errorf("await partition reads"),
	)
	defer cancel()

	membersCount := suite.countMembersHoldingDatabase(coll.Database())

	barrierColl := coll.Database().Collection(
		"partitioningReadsBarrier",
		options.Collection().SetWriteConcern(&writeconcern.WriteConcern{W: membersCount}),
	)
	_, err := barrierColl.InsertOne(ctx, bson.D{})
	suite.Require().NoError(err, "all %d members should replicate the write", membersCount)

	count, err := partitions.ForPartitionAggregation(coll).CountDocuments(ctx, bson.D{})
	suite.Require().NoError(err)
	suite.Require().EqualValues(docsCount, count, "partitioning reads should see all documents")
}

// countMembersHoldingDatabase returns the number of data-bearing members in
// the replica set that holds the given database’s unsharded collections. In
// a sharded cluster, that’s the database’s primary shard.
func (suite *IntegrationTestSuite) countMembersHoldingDatabase(db *mongo.Database) int {
	ctx := suite.T().Context()
	client := db.Client()

	hello, err := util.GetHelloRaw(ctx, client, option.None[*readpref.ReadPref]())
	suite.Require().NoError(err)

	if hello.Lookup("msg").IsZero() {
		var resp struct {
			Hosts, Passives []string
		}
		suite.Require().NoError(bson.Unmarshal(hello, &resp))

		// A standalone has no hosts.
		return max(1, len(resp.Hosts)+len(resp.Passives))
	}

	configDB := client.Database("config")

	var dbDoc struct{ Primary string }
	suite.Require().NoError(
		configDB.Collection("databases").
			FindOne(ctx, bson.D{{"_id", db.Name()}}).
			Decode(&dbDoc),
	)

	var shardDoc struct{ Host string }
	suite.Require().NoError(
		configDB.Collection("shards").
			FindOne(ctx, bson.D{{"_id", dbDoc.Primary}}).
			Decode(&shardDoc),
	)

	// The host string is “setName/host1,host2,…”.
	_, hosts, found := strings.Cut(shardDoc.Host, "/")
	suite.Require().True(found, "shard host string (%#q) should name a replica set", shardDoc.Host)

	return len(strings.Split(hosts, ","))
}

func (suite *IntegrationTestSuite) findPartitionIDRangeTasks(
	verifier *Verifier,
	namespace string,
) []tasks.Task {
	ctx := suite.T().Context()

	cursor, err := verifier.verificationTaskCollection().Find(
		ctx,
		bson.D{
			{"type", tasks.PartitionIDRange},
			{"query_filter.namespace", namespace},
		},
		options.Find().SetSort(bson.D{{"query_filter.partition._id.lowerBound", 1}}),
	)
	suite.Require().NoError(err)

	var rangeTasks []tasks.Task
	suite.Require().NoError(cursor.All(ctx, &rangeTasks))

	return rangeTasks
}

func (suite *IntegrationTestSuite) findChildPartitionTasks(
	verifier *Verifier,
	parentID bson.ObjectID,
) []tasks.Task {
	ctx := suite.T().Context()

	cursor, err := verifier.verificationTaskCollection().Find(
		ctx,
		bson.D{
			{"type", tasks.VerifyDocuments},
			{"parent_task_id", parentID},
		},
		options.Find().SetSort(bson.D{{"query_filter.partition.upperBound", 1}}),
	)
	suite.Require().NoError(err)

	var children []tasks.Task
	suite.Require().NoError(cursor.All(ctx, &children))

	return children
}

func (suite *IntegrationTestSuite) TestPartitionIDRange_MixedIDTypes() {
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

	greatestOID := bsontools.ToRawValue(
		lo.MaxBy(
			lo.FilterMap(
				docs,
				func(doc any, _ int) (bson.ObjectID, bool) {
					oid, ok := doc.(bson.D)[0].Value.(bson.ObjectID)
					return oid, ok
				},
			),
			func(a, b bson.ObjectID) bool { return bytes.Compare(a[:], b[:]) > 0 },
		),
	)

	suite.Require().NoError(
		verifier.partitionCollection(ctx, collTask, 0, collBytes, docsCount),
	)

	// Retrying the collection task shouldn’t duplicate its range tasks, even
	// if the source’s greatest ObjectID changes in between.
	newDoc := bson.D{{"_id", bson.NewObjectID()}, {"payload", "new"}}
	_, err = coll.InsertOne(ctx, newDoc)
	suite.Require().NoError(err)
	docs = append(docs, newDoc)
	suite.waitForPartitioningReads(coll, len(docs))

	suite.Require().NoError(
		verifier.partitionCollection(ctx, collTask, 0, collBytes, docsCount),
	)

	rangeTasks := suite.findPartitionIDRangeTasks(verifier, ns)
	suite.Require().Len(rangeTasks, 3, "range tasks")

	expectedRanges := [][2]bson.RawValue{
		{minKey, minOID},
		{minOID, greatestOID},
		{greatestOID, maxKey},
	}
	for i, rangeTask := range rangeTasks {
		suite.Assert().Equal(tasks.Added, rangeTask.Status)
		suite.Assert().Equal(expectedRanges[i][0], rangeTask.QueryFilter.Partition.Key.Lower, "range %d lower", i)
		suite.Assert().Equal(expectedRanges[i][1], rangeTask.QueryFilter.Partition.Upper, "range %d upper", i)
		suite.Assert().Equal(option.Some(collTask.PrimaryKey), rangeTask.ParentTaskID, "range %d parent", i)
	}

	countVerifyDocsTasks := func() int64 {
		count, err := verifier.verificationTaskCollection().CountDocuments(
			ctx,
			bson.D{{"type", tasks.VerifyDocuments}},
		)
		suite.Require().NoError(err)

		return count
	}

	suite.Require().Zero(
		countVerifyDocsTasks(),
		"collection task should create no document tasks directly",
	)

	rangeTasks = suite.processPartitionIDRangeTasks(verifier, ns)

	var allChildren []tasks.Task

	for i, rangeTask := range rangeTasks {
		suite.Assert().Equal(tasks.Completed, rangeTask.Status, "range %d status", i)

		children := suite.findChildPartitionTasks(verifier, rangeTask.PrimaryKey)
		suite.assertContiguousPartitions(rangeTask, children)

		allChildren = append(allChildren, children...)
	}

	suite.Assert().EqualValues(
		len(allChildren),
		countVerifyDocsTasks(),
		"every document task should belong to a range task",
	)

	suite.Assert().Greater(len(allChildren), len(rangeTasks), "should create multiple partitions")

	// Every document should be in some partition.
	foundIDs := map[string]struct{}{}
	for _, child := range allChildren {
		for _, id := range suite.findIDsInPartition(verifier, child.QueryFilter.Partition) {
			foundIDs[string(id.Type)+string(id.Value)] = struct{}{}
		}
	}

	suite.Assert().Len(foundIDs, len(docs), "partitions should cover all documents")
}

func (suite *IntegrationTestSuite) TestPartitionIDRange_NoObjectIDs() {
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

	// Retrying the collection task should reuse the existing range, even if
	// the source has an ObjectID by then.
	newDoc := bson.D{{"_id", bson.NewObjectID()}, {"payload", "new"}}
	_, err = coll.InsertOne(ctx, newDoc)
	suite.Require().NoError(err)
	docs = append(docs, newDoc)
	suite.waitForPartitioningReads(coll, len(docs))

	suite.Require().NoError(
		verifier.partitionCollection(ctx, collTask, 0, collBytes, docsCount),
	)

	rangeTasks := suite.processPartitionIDRangeTasks(verifier, ns)

	// With no ObjectIDs, a single range spans all _ids.
	suite.Assert().Equal(
		mslices.Of(mslices.Of(minKey, maxKey)),
		lo.Map(
			rangeTasks,
			func(t tasks.Task, _ int) []bson.RawValue {
				return mslices.Of(t.QueryFilter.Partition.Key.Lower, t.QueryFilter.Partition.Upper)
			},
		),
		"range tasks’ bounds",
	)

	var allChildren []tasks.Task

	for _, rangeTask := range rangeTasks {
		children := suite.findChildPartitionTasks(verifier, rangeTask.PrimaryKey)
		suite.assertContiguousPartitions(rangeTask, children)

		allChildren = append(allChildren, children...)
	}

	foundIDs := map[string]struct{}{}
	for _, child := range allChildren {
		for _, id := range suite.findIDsInPartition(verifier, child.QueryFilter.Partition) {
			foundIDs[string(id.Type)+string(id.Value)] = struct{}{}
		}
	}

	suite.Assert().Len(foundIDs, len(docs), "partitions should cover all documents")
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

	objIDRange := [2]bson.RawValue{minOID, maxOID}
	resumeFrom := bsontools.ToRawValue(ids[len(ids)/2])

	rangeTask, err := verifier.ensurePartitionIDRangeTask(
		ctx,
		&partitions.Partition{
			Key: partitions.PartitionKey{Lower: objIDRange[0]},
			Ns: &partitions.Namespace{
				DB:   dbName,
				Coll: collName,
			},
			Upper: objIDRange[1],
		},
		nil,
		ns,
		bson.NewObjectID(),
	)
	suite.Require().NoError(err)

	// Simulate a prior, interrupted attempt that created one partition.
	_, err = verifier.insertPartitionVerificationTask(
		ctx,
		&partitions.Partition{
			Key: partitions.PartitionKey{Lower: objIDRange[0]},
			Ns: &partitions.Namespace{
				DB:   dbName,
				Coll: collName,
			},
			Upper: resumeFrom,
		},
		nil,
		ns,
		option.Some(rangeTask.PrimaryKey),
	)
	suite.Require().NoError(err)

	rangeTasks := suite.processPartitionIDRangeTasks(verifier, ns)
	suite.Require().Len(rangeTasks, 1)
	suite.Assert().Equal(tasks.Completed, rangeTasks[0].Status)

	children := suite.findChildPartitionTasks(verifier, rangeTask.PrimaryKey)
	suite.Require().GreaterOrEqual(len(children), 2, "should resume, creating more partitions")
	suite.assertContiguousPartitions(rangeTask, children)

	// Partitioning should resume where the prior attempt left off.
	suite.Assert().Equal(resumeFrom, children[0].QueryFilter.Partition.Upper)
	suite.Assert().Equal(resumeFrom, children[1].QueryFilter.Partition.Key.Lower)

	// Processing the completed range again (e.g., if the task’s status
	// update failed) should create no more partitions.
	suite.Require().NoError(
		verifier.ProcessPartitionIDRangeTask(ctx, 0, rangeTasks[0]),
	)
	suite.Assert().Len(
		suite.findChildPartitionTasks(verifier, rangeTask.PrimaryKey),
		len(children),
		"reprocessing a finished range should add no partitions",
	)

	suite.Assert().Len(
		suite.findPartitionIDRangeTasks(verifier, ns),
		1,
		"too few partitions to split",
	)
}

func (suite *IntegrationTestSuite) TestPartitionIDRange_SplitObjectIDs() {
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

	// As createPartitionIDRangeTasks does, end the range at the greatest
	// existing ObjectID. (This doesn’t use partitions.FindGreatestObjectID
	// because that may read from a lagging secondary.)
	rangeUpper := bsontools.ToRawValue(
		lo.MaxBy(
			ids,
			func(a, b bson.ObjectID) bool { return bytes.Compare(a[:], b[:]) > 0 },
		),
	)

	_, err = verifier.ensurePartitionIDRangeTask(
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
		bson.NewObjectID(),
	)
	suite.Require().NoError(err)

	rangeTasks := suite.processPartitionIDRangeTasks(verifier, ns)
	suite.Require().Greater(len(rangeTasks), 1, "should split")

	for _, task := range rangeTasks {
		suite.Assert().Equal(tasks.Completed, task.Status, "task %v status", task.PrimaryKey)

		children := suite.findChildPartitionTasks(verifier, task.PrimaryKey)

		splitChildren := suite.findTasksByFilter(
			verifier,
			bson.D{
				{"type", tasks.PartitionIDRange},
				{"parent_task_id", task.PrimaryKey},
			},
		)

		// A task that split creates partitions up to its split point, and
		// its child tasks cover the rest.
		if len(splitChildren) == 0 {
			suite.assertContiguousPartitions(task, children)
			continue
		}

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
	}

	// Together, the tasks’ partitions should tile the entire range.
	allPartitions := suite.findTasksByFilter(
		verifier,
		bson.D{
			{"type", tasks.VerifyDocuments},
			{"query_filter.namespace", ns},
		},
	)

	suite.assertTiling(allPartitions, minOID, rangeUpper)
	suite.assertPartitionsCoverDocs(verifier, allPartitions, len(ids))
}

// TestPartitionIDRange_InterruptAndResume checks that parallel ObjectID
// partitioning, even across a verifier restart, yields partitions that
// exactly tile the _id space.
func (suite *IntegrationTestSuite) TestPartitionIDRange_InterruptAndResume() {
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

	// Splitting adds partitionIDRange tasks to the collection’s 3.
	suite.Assert().Greater(
		len(suite.findPartitionIDRangeTasks(verifier, ns)),
		3,
		"ObjectID partitioning should split",
	)

	partitionTasks := suite.findTasksByFilter(verifier, docTasksFilter)

	suite.assertTiling(partitionTasks, minKey, maxKey)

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

func (suite *IntegrationTestSuite) TestPartitionIDRange_FinishInterruptedSplit() {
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

	root, err := verifier.ensurePartitionIDRangeTask(
		ctx,
		&partitions.Partition{
			Key:   partitions.PartitionKey{Lower: minOID},
			Ns:    namespace,
			Upper: maxOID,
		},
		nil,
		ns,
		bson.NewObjectID(),
	)
	suite.Require().NoError(err)

	split := objectIDSplit{
		from: bson.NewObjectIDFromTimestamp(time.Unix(1_000, 0)),
		mid:  bson.NewObjectIDFromTimestamp(time.Unix(2_000, 0)),
	}

	// Simulate a prior attempt that split but created only one of its two
	// child tasks.
	_, err = verifier.ensurePartitionIDRangeTask(
		ctx,
		&partitions.Partition{
			Key:   partitions.PartitionKey{Lower: bsontools.ToRawValue(split.from)},
			Ns:    namespace,
			Upper: bsontools.ToRawValue(split.mid),
		},
		nil,
		ns,
		root.PrimaryKey,
	)
	suite.Require().NoError(err)

	childrenFilter := bson.D{
		{"type", tasks.PartitionIDRange},
		{"parent_task_id", root.PrimaryKey},
	}

	// Processing the task twice ensures that finishing a split is
	// idempotent.
	for range 2 {
		updated := suite.findTasksByFilter(verifier, bson.D{{"_id", root.PrimaryKey}})
		suite.Require().Len(updated, 1)

		suite.Require().NoError(verifier.ProcessPartitionIDRangeTask(ctx, 0, updated[0]))

		children := suite.findTasksByFilter(verifier, childrenFilter)
		suite.Require().Len(children, 2, "split should create 2 tasks")

		suite.Assert().Equal(
			mslices.Of(
				mslices.Of(bsontools.ToRawValue(split.from), bsontools.ToRawValue(split.mid)),
				mslices.Of(bsontools.ToRawValue(split.mid), maxOID),
			),
			lo.Map(
				children,
				func(t tasks.Task, _ int) []bson.RawValue {
					return mslices.Of(t.QueryFilter.Partition.Key.Lower, t.QueryFilter.Partition.Upper)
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

func (suite *IntegrationTestSuite) TestPartitionIDRange_Reset() {
	ctx := suite.T().Context()

	verifier := suite.BuildVerifier()
	verifier.SetPartitioningScheme(partitions.SchemeID)

	created, err := verifier.CreatePrimaryTaskIfNeeded(ctx)
	suite.Require().NoError(err)
	suite.Require().True(created)
	suite.Require().NoError(verifier.UpdatePrimaryTaskComplete(ctx))

	// ns1’s collection task is in progress. ns2’s is done, but one of its
	// range tasks is in progress.
	ns1 := mslices.Of("foo", "bar")
	ns2 := mslices.Of("qux", "quux")

	taskColl := verifier.verificationTaskCollection()

	for _, ns := range mslices.Of(ns1, ns2) {
		fullNs := ns[0] + "." + ns[1]

		collTask, err := verifier.InsertCollectionVerificationTask(ctx, fullNs)
		suite.Require().NoError(err)

		collTask.Status = lo.Ternary(fullNs == "foo.bar", tasks.Processing, tasks.Completed)
		suite.Require().NoError(verifier.UpdateVerificationTask(ctx, collTask))

		idRanges := mslices.Of(
			[2]bson.RawValue{minKey, minOID},
			[2]bson.RawValue{minOID, maxOID},
			[2]bson.RawValue{maxOID, maxKey},
		)

		for _, idRange := range idRanges {
			_, err := verifier.ensurePartitionIDRangeTask(
				ctx,
				&partitions.Partition{
					Key:   partitions.PartitionKey{Lower: idRange[0]},
					Ns:    &partitions.Namespace{DB: ns[0], Coll: ns[1]},
					Upper: idRange[1],
				},
				nil,
				fullNs,
				collTask.PrimaryKey,
			)
			suite.Require().NoError(err)
		}

		rangeTasks := suite.findPartitionIDRangeTasks(verifier, fullNs)
		suite.Require().Len(rangeTasks, 3)

		for i, status := range mslices.Of(tasks.Completed, tasks.Processing, tasks.Added) {
			_, err := taskColl.UpdateOne(
				ctx,
				bson.D{{"_id", rangeTasks[i].PrimaryKey}},
				bson.D{{"$set", bson.D{{"status", status}}}},
			)
			suite.Require().NoError(err)

			if status == tasks.Added {
				continue
			}

			_, err = verifier.insertPartitionVerificationTask(
				ctx,
				&partitions.Partition{
					Key:   partitions.PartitionKey{Lower: rangeTasks[i].QueryFilter.Partition.Key.Lower},
					Ns:    &partitions.Namespace{DB: ns[0], Coll: ns[1]},
					Upper: rangeTasks[i].QueryFilter.Partition.Upper,
				},
				nil,
				fullNs,
				option.Some(rangeTasks[i].PrimaryKey),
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
	// partitioning, including the range tasks.
	suite.Assert().Zero(countTasks("foo.bar", tasks.PartitionIDRange), "ns1 range tasks")
	suite.Assert().Zero(countTasks("foo.bar", tasks.VerifyDocuments), "ns1 document tasks")

	// ns2’s in-progress range task should be reset but keep its
	// partitions so that it can resume.
	rangeTasks := suite.findPartitionIDRangeTasks(verifier, "qux.quux")
	suite.Require().Len(rangeTasks, 3)
	suite.Assert().Equal(
		mslices.Of(tasks.Completed, tasks.Added, tasks.Added),
		lo.Map(rangeTasks, func(t tasks.Task, _ int) tasks.Status { return t.Status }),
		"ns2 range task statuses",
	)
	suite.Assert().EqualValues(2, countTasks("qux.quux", tasks.VerifyDocuments), "ns2 document tasks")
}

// assertContiguousPartitions asserts that the given partitions, sorted by
// upper bound, exactly span the given partitionIDRange task’s range.
func (suite *IntegrationTestSuite) assertContiguousPartitions(
	rangeTask tasks.Task,
	children []tasks.Task,
) {
	suite.assertTiling(
		children,
		rangeTask.QueryFilter.Partition.Key.Lower,
		rangeTask.QueryFilter.Partition.Upper,
	)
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
