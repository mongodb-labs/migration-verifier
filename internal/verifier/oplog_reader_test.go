package verifier

import (
	"io"
	"strings"
	"time"

	"github.com/10gen/migration-verifier/chanutil"
	"github.com/10gen/migration-verifier/contextplus"
	"github.com/10gen/migration-verifier/internal/logger"
	"github.com/10gen/migration-verifier/internal/util"
	"github.com/10gen/migration-verifier/mbson"
	"github.com/10gen/migration-verifier/mslices"
	"github.com/mongodb-labs/migration-tools/synctools"
	"github.com/rs/zerolog"
	"github.com/samber/lo"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// TestOplogReader_SourceDDL verifies that source DDL crashes the oplog reader
// by default.
func (suite *IntegrationTestSuite) TestOplogReader_SourceDDL() {
	ctx := suite.Context()

	verifier := suite.BuildVerifier()

	if suite.GetTopology(verifier.srcClient) == util.TopologySharded {
		suite.T().Skipf("oplog mode is only for unsharded clusters")
	}

	var reader changeReader = verifier.newOplogReader(
		nil,
		src,
		verifier.srcClient,
		*verifier.srcClusterInfo,
	)

	dbName := suite.DBNameForTest()

	coll := verifier.srcClient.Database(dbName).Collection("coll")

	eg, egCtx := contextplus.ErrGroup(ctx)
	suite.Require().NoError(reader.start(egCtx, eg))
	lo.Must(coll.InsertOne(ctx, bson.D{{"_id", "hey"}}))

	batchReceiver := reader.getReadChannel()

	timer := time.NewTimer(time.Minute)

	channelOpen := true
	for channelOpen {
		var batch eventBatch
		select {
		case <-ctx.Done():
			suite.Require().NoError(ctx.Err())
		case <-timer.C:
			suite.Require().Fail("should read batch channel")
		case batch, channelOpen = <-batchReceiver:
			if channelOpen {
				suite.T().Logf("got batch: %+v", batch)
			}
		}
	}

	err := eg.Wait()
	suite.Assert().ErrorAs(err, &UnknownEventError{})

	// Confirm that the error text is wrapped:
	suite.Assert().Contains(err.Error(), "reading")
}

// TestOplogReader_SourceDDL_WarnMost verifies that warnMost logs warnings for
// allow-listed source DDL, while non-allow-listed DDL still returns an error.
func (suite *IntegrationTestSuite) TestOplogReader_SourceDDL_WarnMost() {
	ctx := suite.Context()

	verifier := suite.BuildVerifier()

	if suite.GetTopology(verifier.srcClient) == util.TopologySharded {
		suite.T().Skipf("oplog mode is only for unsharded clusters")
	}

	var logBuf synctools.Buffer
	combined := io.MultiWriter(verifier.logger.Writer(), &logBuf)
	zl := zerolog.New(combined).Level(zerolog.GlobalLevel()).With().Timestamp().Logger()
	verifier.logger = logger.NewLogger(&zl, combined)

	oplogReader := verifier.newOplogReader(
		nil,
		src,
		verifier.srcClient,
		*verifier.srcClusterInfo,
	)
	oplogReader.onDDLEvent = onDDLEventWarnMost

	var reader changeReader = oplogReader

	dbName := suite.DBNameForTest()

	coll := verifier.srcClient.Database(dbName).Collection("coll")

	eg, egCtx := contextplus.ErrGroup(ctx)
	suite.Require().NoError(reader.start(egCtx, eg))
	lo.Must(coll.InsertOne(ctx, bson.D{{"_id", "hey"}, {"x", 1}}))

	// Index build on a pre-existing collection:
	indexName, err := coll.Indexes().CreateOne(ctx, mongo.IndexModel{Keys: bson.D{{"x", 1}}})
	suite.Require().NoError(err)

	canModifyIndex := verifier.srcClusterInfo.VersionArray[0] >= 6

	// collMod with prepareUnique requires v6+
	if canModifyIndex {
		suite.Require().NoError(
			coll.Database().RunCommand(
				ctx,
				bson.D{
					{"collMod", coll.Name()},
					{"index", bson.D{
						{"keyPattern", bson.D{{"x", 1}}},
						{"prepareUnique", true},
					}},
				},
			).Err(),
		)
	}

	suite.Require().NoError(coll.Indexes().DropOne(ctx, indexName))

	// Index build on an empty collection:
	_, err = coll.Database().Collection("othercoll").Indexes().
		CreateOne(ctx, mongo.IndexModel{Keys: bson.D{{"x", 1}}})
	suite.Require().NoError(err)

	suite.Require().NoError(
		coll.Database().Client().Database("admin").RunCommand(
			ctx,
			bson.D{
				{"renameCollection", coll.Database().Name() + "." + coll.Name()},
				{"to", coll.Database().Name() + ".coll2"},
			},
		).Err(),
	)

	batchReceiver := reader.getReadChannel()

	timer := time.NewTimer(time.Minute)

	channelOpen := true
	for channelOpen {
		var batch eventBatch
		select {
		case <-ctx.Done():
			suite.Require().NoError(ctx.Err())
		case <-timer.C:
			suite.Require().Fail("should read batch channel")
		case batch, channelOpen = <-batchReceiver:
			if channelOpen {
				suite.T().Logf("got batch: %+v", batch)
			}
		}
	}

	err = eg.Wait()
	suite.Assert().ErrorAs(err, &UnknownEventError{})

	// Confirm that the error text is wrapped:
	suite.Assert().Contains(err.Error(), "reading")

	expectedCmds := []string{
		`"create"`, // quotes disambiguate from createIndexes
		"createIndexes",
		"dropIndexes",
		"renameCollection",
	}

	if canModifyIndex {
		expectedCmds = append(expectedCmds, "collMod")
	}

	logStr := string(logBuf.Bytes())
	for _, cmdName := range expectedCmds {
		suite.Assert().True(
			strings.Contains(logStr, cmdName),
			"DDL warning log should mention %q", cmdName,
		)
	}
}

// TestOplogReader_Documents verifies that the oplog reader sees & publishes
// document changes on the source.
func (suite *IntegrationTestSuite) TestOplogReader_Documents() {
	ctx := suite.Context()

	verifier := suite.BuildVerifier()

	dbName := suite.DBNameForTest()

	coll := verifier.srcClient.Database(dbName).Collection("coll")

	outFilterColl := verifier.srcClient.
		Database(suite.DBNameForTest()).
		Collection("coll2")

	lo.Must(coll.InsertOne(ctx, bson.D{{"_id", "hey"}}))
	lo.Must(outFilterColl.InsertOne(ctx, bson.D{{"_id", "hey"}}))

	if suite.GetTopology(verifier.srcClient) == util.TopologySharded {
		suite.T().Skipf("oplog mode is only for unsharded clusters")
	}

	var reader changeReader = verifier.newOplogReader(
		mslices.Of(FullName(coll)),
		src,
		verifier.srcClient,
		*verifier.srcClusterInfo,
	)

	batchReceiver := reader.getReadChannel()

	var lastResumeTokenTS bson.Timestamp

	var gotEmptyBatch bool

	getBatch := func() eventBatch {
		for {
			batchOpt, err := chanutil.ReadWithDoneCheck(ctx, batchReceiver)
			suite.Require().NoError(err, "receive batch from channel")

			batch, isOpen := batchOpt.Get()
			suite.Require().True(isOpen, "channel should still be open")

			rtTS, err := mbson.Lookup[bson.Timestamp](batch.resumeToken, "ts")
			suite.Require().NoError(err)

			lastResumeTokenTS = rtTS

			// Skip empty batches (e.g., periodic no-op oplog entries)
			if len(batch.events) == 0 {
				gotEmptyBatch = true
				continue
			}

			suite.Require().False(
				rtTS.Before(*lo.Must(lo.Last(batch.events)).ClusterTime),
				"resume token must not predate the last event",
			)

			return batch
		}
	}

	eg, egCtx := contextplus.ErrGroup(ctx)
	suite.Require().NoError(reader.start(egCtx, eg))

	// Write a no-op to the oplog to ensure that the reader sends this to the
	// channel as an empty batch.
	suite.Require().NoError(
		verifier.srcClient.Database("admin").RunCommand(
			ctx,
			bson.D{
				{"appendOplogNote", 1},
				{"data", bson.D{{"test", suite.T().Name()}}},
			},
		).Err(),
	)

	// NB: This should be the first event we see because, before it, the
	// oplog has only a no-op and an op for an out-filter namespace.
	suite.Run(
		"insert one",
		func() {
			gotEmptyBatch = false

			raw := lo.Must(bson.Marshal(bson.D{{"_id", "ho"}}))
			lo.Must(coll.InsertOne(ctx, raw))
			batch := getBatch()
			event := batch.events[0]

			suite.Assert().Equal(
				NewNamespace(dbName, coll.Name()),
				event.Ns,
			)
			suite.Assert().Equal("insert", event.OpType)
			suite.Assert().Equal("ho", lo.Must(mbson.CastRawValue[string](event.DocID.MustGet())))
			suite.Assert().EqualValues(len(raw), event.FullDocLen.MustGet(), "doc length")

			suite.Assert().True(gotEmptyBatch, "should have seen an empty batch before this event")
		},
	)

	suite.Run(
		"update one",
		func() {
			lo.Must(coll.UpdateOne(
				ctx,
				bson.D{{"_id", "hey"}},
				bson.D{{"$set", bson.D{{"foo", "bar"}}}},
			))

			batch := getBatch()
			event := batch.events[0]

			suite.Assert().Equal(
				NewNamespace(dbName, coll.Name()),
				event.Ns,
			)
			suite.Assert().Equal("update", event.OpType)
			suite.Assert().Equal("hey", lo.Must(mbson.CastRawValue[string](event.DocID.MustGet())))
		},
	)

	suite.Run(
		"replace one",
		func() {
			raw := lo.Must(bson.Marshal(bson.D{{"_id", "ho"}, {"a", "b"}}))

			lo.Must(coll.ReplaceOne(ctx, bson.D{{"_id", "ho"}}, raw))
			batch := getBatch()
			event := batch.events[0]

			suite.Assert().Equal(
				NewNamespace(dbName, coll.Name()),
				event.Ns,
			)
			suite.Assert().Equal("replace", event.OpType)
			suite.Assert().Equal("ho", lo.Must(mbson.CastRawValue[string](event.DocID.MustGet())))
			suite.Assert().EqualValues(len(raw), event.FullDocLen.MustGet(), "doc length")
		},
	)

	suite.Run(
		"delete one",
		func() {
			// Now check that the reader understands bulk inserts.
			lo.Must(coll.DeleteOne(ctx, bson.D{{"_id", "hey"}}))
			batch := getBatch()
			event := batch.events[0]

			suite.Assert().Equal(
				NewNamespace(dbName, coll.Name()),
				event.Ns,
			)
			suite.Assert().Equal("delete", event.OpType)
			suite.Assert().Equal("hey", lo.Must(mbson.CastRawValue[string](event.DocID.MustGet())))
		},
	)

	bulkDocs := []bson.D{
		{{"_id", 1.25}},
		{{"_id", 1.5}},
		{{"_id", 1.75}},
		{{"_id", 2.25}},
	}

	suite.Run(
		"bulk insert",
		func() {
			lo.Must(coll.InsertMany(ctx, lo.ToAnySlice(bulkDocs)))

			docLen := len(lo.Must(bson.Marshal(bulkDocs[0])))

			events := []ParsedEvent{}

			for len(events) < 4 {
				batch := getBatch()
				events = append(events, batch.events...)
			}

			suite.Require().Len(events, 4)

			for i, event := range events {
				suite.Assert().Equal("insert", event.OpType)
				suite.Assert().EqualValues(docLen, event.FullDocLen.MustGet())

				suite.Assert().Equal(
					bulkDocs[i][0].Value,
					lo.Must(mbson.CastRawValue[float64](event.DocID.MustGet())),
					"events[%d].DocID", i,
				)
			}
		},
	)

	suite.Run(
		"bulk update",
		func() {
			docIDs := lo.Map(
				bulkDocs,
				func(d bson.D, _ int) any {
					return d[0].Value
				},
			)

			lo.Must(coll.UpdateMany(
				ctx,
				bson.D{{"_id", bson.D{{"$in", docIDs}}}},
				bson.D{{"$set", bson.D{{"aa", "bb"}}}},
			))

			events := []ParsedEvent{}

			for len(events) < 4 {
				batch := getBatch()
				events = append(events, batch.events...)
			}

			suite.Require().Len(events, 4)

			for _, event := range events {
				suite.Assert().Equal("update", event.OpType)
			}

			eventDocIDs := lo.Map(
				events,
				func(event ParsedEvent, _ int) any {
					return lo.Must(mbson.CastRawValue[float64](event.DocID.MustGet()))
				},
			)

			suite.Assert().ElementsMatch(docIDs, eventDocIDs)
		},
	)

	suite.Run(
		"bulk delete",
		func() {
			docIDs := lo.Map(
				bulkDocs,
				func(d bson.D, _ int) any {
					return d[0].Value
				},
			)

			lo.Must(coll.DeleteMany(ctx, bson.D{{"_id", bson.D{{"$in", docIDs}}}}))

			events := []ParsedEvent{}

			for len(events) < 4 {
				batch := getBatch()
				events = append(events, batch.events...)
			}

			suite.Require().Len(events, 4)

			for _, event := range events {
				suite.Assert().Equal("delete", event.OpType)
			}

			eventDocIDs := lo.Map(
				events,
				func(event ParsedEvent, _ int) any {
					return lo.Must(mbson.CastRawValue[float64](event.DocID.MustGet()))
				},
			)

			suite.Assert().ElementsMatch(docIDs, eventDocIDs)
		},
	)

	reader.setWritesOff(lastResumeTokenTS)
	suite.Require().NoError(eg.Wait())
}
