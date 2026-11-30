package verifier

// This file holds logic to prepare visual summaries of various aspects
// of the verification: how many mismatches, rates of processing,
// number of docs/namespaces/bytes, progress, etc.

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/10gen/migration-verifier/contextplus"
	"github.com/10gen/migration-verifier/history"
	"github.com/10gen/migration-verifier/internal/logger"
	"github.com/10gen/migration-verifier/internal/reportutils"
	"github.com/10gen/migration-verifier/internal/retry"
	"github.com/10gen/migration-verifier/internal/types"
	"github.com/10gen/migration-verifier/internal/verifier/api"
	"github.com/10gen/migration-verifier/internal/verifier/tasks"
	"github.com/10gen/migration-verifier/mslices"
	"github.com/mongodb-labs/migration-tools/option"
	"github.com/olekukonko/tablewriter"
	"github.com/pkg/errors"
	"github.com/samber/lo"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const (
	changeEventsTableMaxSize = 10

	lagWarnThreshold        = 2 * time.Minute
	saturationWarnThreshold = 0.9
)

// NOTE: Each of the following should print one trailing and one final
// newline.

// Returned booleans indicate:
//   - whether any (non-ignored) mismatches were found
//   - whether any incomplete tasks were found
func (verifier *Verifier) reportCollectionMetadataMismatches(ctx context.Context, out io.Writer) (bool, bool, error) {
	generation, _ := verifier.getGeneration()

	failedTasks, incompleteTasksCount, err := FetchMismatchTasksAndIncompleteCount(
		ctx,
		verifier.logger,
		verifier.verificationTaskCollection(),
		mslices.Of(tasks.VerifyCollection),
		generation,
	)
	if err != nil {
		return false, false, err
	}

	anyAreIncomplete := incompleteTasksCount > 0

	if len(failedTasks) == 0 {
		return false, anyAreIncomplete, nil
	}

	table := tablewriter.NewWriter(out)
	table.SetHeader([]string{"Index", "Cluster", "Field", "Namespace", "Details"})

	mismatches, err := getNamespaceMismatchesForGeneration(
		ctx,
		verifier.verificationDatabase(),
		generation,
	)
	if err != nil {
		return false, false, errors.Wrapf(
			err,
			"fetching generation %d’s namespace mismatches",
			generation,
		)
	}

	toleratedCount := 0

	for _, f := range mismatches {
		if len(verifier.indexSpecTolerances) > 0 {
			apiMM := f.APINSMismatchInfo()
			if apiMM.Aspect == api.NSMismatchAspectIndex && tolerancesObscureMismatch(verifier.indexSpecTolerances, apiMM) {
				toleratedCount++
				continue
			}
		}

		table.Append([]string{
			fmt.Sprintf("%v", f.ID),
			f.Cluster,
			f.Field,
			f.NameSpace,
			f.Details,
		})
	}

	if toleratedCount > 0 {
		fmt.Fprintf(out, "\nIgnored index mismatches: %d\n", toleratedCount)
	}

	shownCount := len(mismatches) - toleratedCount

	if shownCount > 0 {
		_, _ = out.Write([]byte("\nCollections/Indexes in failed or retry status:\n"))
		table.Render()
	}

	return shownCount > 0, anyAreIncomplete, nil
}

// anyPartitionIDRangeTasksIncomplete indicates whether any of the given
// generation’s partitionIDRange tasks has yet to complete.
func (verifier *Verifier) anyPartitionIDRangeTasksIncomplete(
	ctx context.Context,
	generation int,
) (bool, error) {
	var found bool

	err := retry.New().WithCallback(
		func(ctx context.Context, _ *retry.FuncInfo) error {
			err := verifier.verificationTaskCollection().FindOne(
				ctx,
				bson.D{
					{"generation", generation},
					{"type", tasks.PartitionIDRange},
					{"status", bson.D{{"$ne", tasks.Completed}}},
				},
				options.FindOne().SetProjection(bson.D{{"_id", 1}}),
			).Err()

			if errors.Is(err, mongo.ErrNoDocuments) {
				found = false
				return nil
			}

			found = err == nil

			return err
		},
		"checking for generation %d’s incomplete %#q tasks",
		generation,
		tasks.PartitionIDRange,
	).Run(ctx, verifier.logger)

	return found, err
}

func (verifier *Verifier) reportDocumentMismatches(ctx context.Context, strBuilder *strings.Builder) (option.Option[time.Duration], bool, error) {
	generation, _ := verifier.getGeneration()

	failedTasks, incompleteTasksCount, err := FetchMismatchTasksAndIncompleteCount(
		ctx,
		verifier.logger,
		verifier.verificationTaskCollection(),
		mslices.Of(tasks.VerifyDocuments, tasks.PartitionIDRange),
		generation,
	)
	if err != nil {
		return option.None[time.Duration](), false, err
	}

	anyAreIncomplete := incompleteTasksCount > 0

	if !anyAreIncomplete {
		// An unfinished _id-partitioning task may yet create more
		// document tasks.
		anyAreIncomplete, err = verifier.anyPartitionIDRangeTasksIncomplete(ctx, generation)
		if err != nil {
			return option.None[time.Duration](), false, err
		}
	}

	if len(failedTasks) == 0 {
		// Nothing has failed/mismatched, so there’s nothing to print.
		return option.None[time.Duration](), anyAreIncomplete, nil
	}

	strBuilder.WriteString("\n")

	reportData, err := getDocumentMismatchReportData(
		ctx,
		verifier.verificationDatabase(),
		generation,
		verifier.failureDisplaySize,
	)
	if err != nil {
		return option.None[time.Duration](), false, errors.Wrapf(
			err,
			"fetching most persistent discrepancies",
		)
	}

	showMismatchDuration := generation > 0

	if len(reportData.ContentDiffers) > 0 {
		mismatchedDocsTable := tablewriter.NewWriter(strBuilder)

		headers := mslices.Of(
			"Src NS",
			"Doc ID",
			"Field",
			"Details",
		)

		if showMismatchDuration {
			headers = append(headers, "Duration")
		}
		mismatchedDocsTable.SetHeader(headers)

		tableIsComplete := reportData.Counts.ContentDiffers == int64(len(reportData.ContentDiffers))

		for _, m := range reportData.ContentDiffers {
			if m.Detail.DocumentIsMissing() {
				panic(fmt.Sprintf("found missing-type mismatch but expected content-differs: %+v", m))
			}

			cells := mslices.Of(
				m.Detail.NameSpace,
				fmt.Sprint(m.Detail.ID),
				m.Detail.Field,
				m.Detail.Details,
			)

			if showMismatchDuration {
				times := m.Detail.MismatchHistory
				duration := time.Duration(times.DurationMS) * time.Millisecond

				cells = append(cells, reportutils.DurationToHMS(duration))
			}

			mismatchedDocsTable.Append(cells)
		}

		strBuilder.WriteString("\n")
		if tableIsComplete {
			fmt.Fprintf(
				strBuilder,
				"All %s documents found with differing content:\n",
				reportutils.FmtReal(reportData.Counts.ContentDiffers),
			)
		} else {
			fmt.Fprintf(
				strBuilder,
				"First %s of %s documents found with differing content:\n",
				reportutils.FmtReal(verifier.failureDisplaySize),
				reportutils.FmtReal(reportData.Counts.ContentDiffers),
			)
		}

		mismatchedDocsTable.Render()
	}

	if len(reportData.MissingOnDst) > 0 {
		missingDocsTable := tablewriter.NewWriter(strBuilder)

		headers := mslices.Of(
			"Src NS",
			"Doc ID",
		)

		if showMismatchDuration {
			headers = append(headers, "Duration")
		}

		missingDocsTable.SetHeader(headers)

		tableIsComplete := reportData.Counts.MissingOnDst == int64(len(reportData.MissingOnDst))

		for _, d := range reportData.MissingOnDst {
			if !d.Detail.DocumentIsMissing() {
				panic(fmt.Sprintf("MissingOnDst: found content-mismatch mismatch but expected missing: %+v", reportData))
			}

			cells := mslices.Of(
				d.Detail.NameSpace,
				fmt.Sprint(d.Detail.ID),
			)

			if showMismatchDuration {
				times := d.Detail.MismatchHistory
				duration := time.Duration(times.DurationMS) * time.Millisecond

				cells = append(cells, reportutils.DurationToHMS(duration))
			}

			missingDocsTable.Append(cells)
		}

		strBuilder.WriteString("\n")

		if tableIsComplete {
			fmt.Fprintf(
				strBuilder,
				"All %s documents found missing on the destination:\n",
				reportutils.FmtReal(reportData.Counts.MissingOnDst),
			)
		} else {
			fmt.Fprintf(
				strBuilder,
				"First %s of %s documents found missing on the destination:\n",
				reportutils.FmtReal(verifier.failureDisplaySize),
				reportutils.FmtReal(reportData.Counts.MissingOnDst),
			)
		}

		missingDocsTable.Render()
	}

	if len(reportData.ExtraOnDst) > 0 {
		extraDocsTable := tablewriter.NewWriter(strBuilder)

		headers := mslices.Of(
			"Src NS",
			"Doc ID",
		)

		if showMismatchDuration {
			headers = append(headers, "Duration")
		}

		extraDocsTable.SetHeader(headers)

		tableIsComplete := reportData.Counts.ExtraOnDst == int64(len(reportData.ExtraOnDst))

		for _, d := range reportData.ExtraOnDst {
			if !d.Detail.DocumentIsMissing() {
				panic(fmt.Sprintf("ExtraOnDst: found content-mismatch mismatch but expected missing (%+v); reportData = %+v", d, reportData))
			}

			cells := mslices.Of(
				d.Detail.NameSpace,
				fmt.Sprint(d.Detail.ID),
			)

			if showMismatchDuration {
				times := d.Detail.MismatchHistory
				duration := time.Duration(times.DurationMS) * time.Millisecond

				cells = append(cells, reportutils.DurationToHMS(duration))
			}

			extraDocsTable.Append(cells)
		}

		strBuilder.WriteString("\n")

		if tableIsComplete {
			fmt.Fprintf(
				strBuilder,
				"All %s documents found only on the destination:\n",
				reportutils.FmtReal(reportData.Counts.ExtraOnDst),
			)
		} else {
			fmt.Fprintf(
				strBuilder,
				"First %s of %s documents found only on the destination:\n",
				reportutils.FmtReal(verifier.failureDisplaySize),
				reportutils.FmtReal(reportData.Counts.ExtraOnDst),
			)
		}

		extraDocsTable.Render()
	}

	var longestDurationOpt option.Option[time.Duration]

	allShownMismatches := lo.Map(
		lo.Flatten(mslices.Of(
			reportData.ContentDiffers,
			reportData.MissingOnDst,
			reportData.ExtraOnDst,
		)),
		func(mi MismatchInfo, _ int) time.Duration {
			return time.Duration(mi.Detail.MismatchHistory.DurationMS) * time.Millisecond
		},
	)

	if len(allShownMismatches) > 0 {
		longestDurationOpt = option.Some(lo.Max(allShownMismatches))
	}

	return longestDurationOpt, anyAreIncomplete, nil
}

// FetchMismatchTasksAndIncompleteCount returns the # of tasks marked mismatched
// for the given generation & task types, and the number of incomplete tasks of
// those types.
func FetchMismatchTasksAndIncompleteCount(
	ctx context.Context,
	logger *logger.Logger,
	coll *mongo.Collection,
	taskTypes []tasks.Type,
	generation int,
) ([]tasks.Task, int64, error) {
	var failedTasks []tasks.Task
	var incompleteCount int64

	baseFilter := bson.D{
		{"generation", generation},
		{"type", bson.D{{"$in", taskTypes}}},
	}

	err := retry.New().WithCallback(
		func(ctxIn context.Context, _ *retry.FuncInfo) error {
			// Discard any results from a prior, failed attempt.
			failedTasks = nil

			eg, ctx := contextplus.ErrGroup(ctxIn)

			eg.Go(func() error {
				cur, err := coll.Find(
					ctx,
					append(
						slices.Clone(baseFilter),
						bson.E{"status", bson.D{{"$in", mismatchStatuses.ToSlice()}}},
					),
				)
				if err != nil {
					return errors.Wrap(err, "finding failed tasks")
				}

				if err := cur.All(ctx, &failedTasks); err != nil {
					return errors.Wrap(err, "reading failed tasks")
				}
				return nil
			})

			eg.Go(func() error {
				var err error
				incompleteCount, err = coll.CountDocuments(
					ctx,
					append(
						slices.Clone(baseFilter),
						bson.E{"status", bson.D{{
							"$nin",
							finishedStatuses.ToSlice(),
						}}},
					),
				)
				return errors.Wrap(err, "counting incomplete tasks")
			})

			return eg.Wait()
		},
		"fetching generation %d’s failed & incomplete %v tasks",
		generation,
		taskTypes,
	).Run(ctx, logger)

	return failedTasks, incompleteCount, err
}

type comparisonStatistics struct {
	totalDocs, comparedDocs   types.DocumentCount
	totalBytes, comparedBytes types.ByteCount
	totalNss, completedNss    types.NamespaceCount
	activeWorkers             int
	nsStats                   []NamespaceStats
	nsWorkerStatus            map[string][]WorkerStatus
}

func (verifier *Verifier) getComparisonStatistics(
	ctx context.Context,
	generation int,
	includeWorkerDeltas bool,
) (comparisonStatistics, error) {
	stats, err := verifier.GetPersistedNamespaceStatistics(ctx, generation)
	if err != nil {
		return comparisonStatistics{}, err
	}

	// The verifier sometimes ends up enqueueing an extra generation
	// with no tasks. For now we’ll quietly no-op when that happens.
	if len(stats) == 0 {
		return comparisonStatistics{}, nil
	}

	var totalDocs, comparedDocs types.DocumentCount
	var totalBytes, comparedBytes types.ByteCount
	var totalNss, completedNss types.NamespaceCount

	for _, result := range stats {
		totalDocs += result.TotalDocs
		comparedDocs += result.DocsCompared
		totalBytes += result.TotalBytes
		comparedBytes += result.BytesCompared

		totalNss++
		// Pending tasks include _id-partitioning tasks, which may yet
		// create more partitions.
		if result.PartitionsDone > 0 && result.TasksPending == 0 {
			completedNss++
		}
	}

	var activeWorkers int
	var perNamespaceWorkerStats map[string][]WorkerStatus
	if includeWorkerDeltas {
		perNamespaceWorkerStats = verifier.getPerNamespaceWorkerStats()
		for _, nsWorkerStats := range perNamespaceWorkerStats {
			for _, workerStats := range nsWorkerStats {
				activeWorkers++
				comparedDocs += workerStats.SrcDocCount
				comparedBytes += workerStats.SrcByteCount
			}
		}
	}

	return comparisonStatistics{
		totalDocs:      totalDocs,
		comparedDocs:   comparedDocs,
		totalBytes:     totalBytes,
		comparedBytes:  comparedBytes,
		totalNss:       totalNss,
		completedNss:   completedNss,
		activeWorkers:  activeWorkers,
		nsStats:        stats,
		nsWorkerStatus: perNamespaceWorkerStats,
	}, nil
}

// Boolean returned indicates whether this generation has any tasks.
func (verifier *Verifier) printNamespaceStatistics(
	ctx context.Context,
	generation int,
	strBuilder *strings.Builder,
) (bool, error) {
	compareStats, err := verifier.getComparisonStatistics(
		ctx,
		generation,
		true,
	)
	if err != nil {
		return false, err
	}

	strBuilder.WriteString("\n")

	totalDocs := compareStats.totalDocs
	comparedDocs := compareStats.comparedDocs
	totalBytes := compareStats.totalBytes
	comparedBytes := compareStats.comparedBytes
	totalNss := compareStats.totalNss
	completedNss := compareStats.completedNss
	activeWorkers := compareStats.activeWorkers

	fmt.Fprintf(
		strBuilder,
		"Namespaces completed: %s of %s (%s%%)\n",
		reportutils.FmtReal(completedNss),
		reportutils.FmtReal(totalNss),
		reportutils.FmtPercent(completedNss, totalNss),
	)

	if activeWorkers > 0 {
		fmt.Fprintf(
			strBuilder,
			"Active document comparison threads: %d of %d\n",
			activeWorkers,
			verifier.numWorkers,
		)
	}

	docsPerSecond := history.RatePer(
		verifier.docsComparedHistory.Get(),
		time.Second,
	)

	bytesPerSecond := history.RatePer(
		verifier.bytesComparedHistory.Get(),
		time.Second,
	)

	perSecondDataUnit := reportutils.FindBestUnit(bytesPerSecond)

	if totalDocs > 0 {
		fmt.Fprintf(
			strBuilder,
			"Total source documents compared: %s of %s (%s%%, %s/sec)\n",
			reportutils.FmtReal(comparedDocs),
			reportutils.FmtReal(totalDocs),
			reportutils.FmtPercent(comparedDocs, totalDocs),
			reportutils.FmtReal(docsPerSecond),
		)
	} else {
		fmt.Fprintf(
			strBuilder,
			"Total source documents compared: %s (%s/sec)\n",
			reportutils.FmtReal(comparedDocs),
			reportutils.FmtReal(docsPerSecond),
		)
	}

	if totalBytes > 0 {
		dataUnit := reportutils.FindBestUnit(totalBytes)

		fmt.Fprintf(
			strBuilder,
			"Total size of those documents: %s of %s %s (%s%%, %s %s/sec)\n",
			reportutils.BytesToUnit(comparedBytes, dataUnit),
			reportutils.BytesToUnit(totalBytes, dataUnit),
			dataUnit,
			reportutils.FmtPercent(comparedBytes, totalBytes),
			reportutils.BytesToUnit(bytesPerSecond, perSecondDataUnit),
			perSecondDataUnit,
		)
	} else {
		dataUnit := reportutils.FindBestUnit(comparedBytes)

		fmt.Fprintf(
			strBuilder,
			"Total size of those documents: %s %s (%s %s/sec)\n",
			reportutils.BytesToUnit(comparedBytes, dataUnit),
			dataUnit,
			reportutils.BytesToUnit(bytesPerSecond, perSecondDataUnit),
			perSecondDataUnit,
		)
	}

	table := tablewriter.NewWriter(strBuilder)

	headers := []string{"Src Namespace", "Threads", "Src Docs Compared", "Src Data Compared"}
	table.SetHeader(headers)

	tableHasRows := false

	for _, result := range compareStats.nsStats {
		if result.PartitionsProcessing == 0 {
			continue
		}

		tableHasRows = true

		var threads int

		docsCompared := result.DocsCompared
		bytesCompared := result.BytesCompared

		if nsWorkerStats, ok := compareStats.nsWorkerStatus[result.Namespace]; ok {
			threads = len(nsWorkerStats)

			for _, workerStats := range nsWorkerStats {
				docsCompared += workerStats.SrcDocCount
				bytesCompared += workerStats.SrcByteCount
			}
		}

		row := []string{result.Namespace, reportutils.FmtReal(threads)}

		var docsCell string

		if result.TotalDocs > 0 {
			docsCell = fmt.Sprintf("%s of %s (%s%%)",
				reportutils.FmtReal(docsCompared),
				reportutils.FmtReal(result.TotalDocs),
				reportutils.FmtPercent(docsCompared, result.TotalDocs),
			)
		} else {
			docsCell = reportutils.FmtReal(docsCompared)
		}

		row = append(row, docsCell)

		var dataCell string

		if result.TotalBytes > 0 {
			dataUnit := reportutils.FindBestUnit(result.TotalBytes)

			dataCell = fmt.Sprintf("%s of %s %s (%s%%)",
				reportutils.BytesToUnit(bytesCompared, dataUnit),
				reportutils.BytesToUnit(result.TotalBytes, dataUnit),
				dataUnit,
				reportutils.FmtPercent(bytesCompared, result.TotalBytes),
			)
		} else {
			dataUnit := reportutils.FindBestUnit(bytesCompared)

			dataCell = fmt.Sprintf("%s %s",
				reportutils.BytesToUnit(bytesCompared, dataUnit),
				dataUnit,
			)
		}

		row = append(row, dataCell)

		table.Append(row)
	}

	if tableHasRows {
		strBuilder.WriteString("\nNamespaces in progress:\n")
		table.Render()
	}

	return true, nil
}

func (verifier *Verifier) printEndOfGenerationStatistics(
	ctx context.Context,
	generation int,
	strBuilder *strings.Builder,
	now time.Time,
) (bool, error) {
	stats, err := verifier.GetPersistedNamespaceStatistics(ctx, generation)
	if err != nil {
		return false, err
	}

	// The verifier sometimes ends up enqueueing an extra generation
	// with no tasks. For now we’ll quietly no-op when that happens.
	if len(stats) == 0 {
		return false, nil
	}

	var comparedDocs types.DocumentCount
	var comparedBytes types.ByteCount
	var completedNss types.NamespaceCount

	for _, result := range stats {
		comparedDocs += result.DocsCompared
		comparedBytes += result.BytesCompared

		if result.TasksPending == 0 {
			completedNss++
		}
	}

	strBuilder.WriteString("\n")

	fmt.Fprintf(
		strBuilder,
		"Namespaces compared: %s\n",
		reportutils.FmtReal(completedNss),
	)

	dataUnit := reportutils.FindBestUnit(comparedBytes)

	elapsed := now.Sub(verifier.generationStartTime)

	docsPerSecond := float64(comparedDocs) / elapsed.Seconds()
	bytesPerSecond := float64(comparedBytes) / elapsed.Seconds()
	perSecondDataUnit := reportutils.FindBestUnit(bytesPerSecond)

	fmt.Fprintf(
		strBuilder,
		"Source documents compared: %s (%s/sec)\n",
		reportutils.FmtReal(comparedDocs),
		reportutils.FmtReal(docsPerSecond),
	)

	fmt.Fprintf(
		strBuilder,
		"Total size of those documents: %s %s (%s %s/sec)\n",
		reportutils.BytesToUnit(comparedBytes, dataUnit),
		dataUnit,
		reportutils.BytesToUnit(bytesPerSecond, perSecondDataUnit),
		perSecondDataUnit,
	)

	strBuilder.WriteString("\n")

	verifier.printCumulativeChangeEventTable(strBuilder)

	return true, nil
}

func (verifier *Verifier) printCumulativeChangeEventTable(out io.Writer) {
	srcCounts := verifier.srcChangeReader.GetCumulativeEventCounts()
	dstCounts := verifier.dstChangeReader.GetCumulativeEventCounts()

	type eventColumn struct {
		name     string
		srcCount int64
		dstCount int64
	}

	allColumns := []eventColumn{
		{"insert", srcCounts.Insert, dstCounts.Insert},
		{"update", srcCounts.Update, dstCounts.Update},
		{"replace", srcCounts.Replace, dstCounts.Replace},
		{"delete", srcCounts.Delete, dstCounts.Delete},
		{"DDL", srcCounts.CountDDL(), dstCounts.CountDDL()},
	}

	fmt.Fprintf(out, "Cumulative change events seen:\n")

	columns := allColumns

	headers := []string{"Cluster"}
	for _, col := range columns {
		headers = append(headers, col.name)
	}

	table := tablewriter.NewWriter(out)
	table.SetHeader(headers)

	for _, row := range []struct {
		name   string
		getter func(eventColumn) int64
	}{
		{"Source", func(c eventColumn) int64 { return c.srcCount }},
		{"Destination", func(c eventColumn) int64 { return c.dstCount }},
	} {
		cells := []string{row.name}
		for _, col := range columns {
			cells = append(cells, reportutils.FmtReal(row.getter(col)))
		}

		table.Append(cells)
	}

	table.Render()

	if ddlCount := srcCounts.CountDDL(); ddlCount > 0 {
		if time.Since(time.Unix(0, verifier.lastDDLWarnTime.Load())) >= time.Minute {
			verifier.logger.Warn().
				Int64("ddlEventsCount", ddlCount).
				Msg("Source DDL changes detected. Manually confirm their proper replication.")
			verifier.lastDDLWarnTime.Store(time.Now().UnixNano())
		}
	}
}

func (verifier *Verifier) printChangeEventStatistics(builder io.Writer) int64 {
	var eventsTable *tablewriter.Table

	totalEventsForBothClusters := int64(0)

	var lastSrcOpTime, lastDstOpTime bson.Timestamp

	verifier.srcLastRecheckedTS.Load(func(t bson.Timestamp) {
		lastSrcOpTime = t
	})
	verifier.dstLastRecheckedTS.Load(func(t bson.Timestamp) {
		lastDstOpTime = t
	})

	for _, cluster := range []struct {
		title               string
		csReader            changeReader
		lastRecheckedOpTime bson.Timestamp
	}{
		{"Source", verifier.srcChangeReader, lastSrcOpTime},
		{"Destination", verifier.dstChangeReader, lastDstOpTime},
	} {
		fmt.Fprint(builder, "\n")

		nsStats := cluster.csReader.getEventRecorder().Read()

		activeNamespacesCount := len(nsStats)

		totalEvents := int64(0)
		nsTotals := map[string]int64{}
		for ns, events := range nsStats {
			nsTotals[ns] = events.Total()
			totalEvents += nsTotals[ns]
		}

		eventsDescr := "none"
		if totalEvents > 0 {
			eventsDescr = fmt.Sprintf(
				"%s total, across %s namespace(s)",
				reportutils.FmtReal(totalEvents),
				reportutils.FmtReal(activeNamespacesCount),
			)
		}

		totalEventsForBothClusters += totalEvents

		logPieces := []string{}

		if eps, has := cluster.csReader.getEventsPerSecond().Get(); has {
			logPieces = append(
				logPieces,
				fmt.Sprintf(
					"%s writes/sec",
					reportutils.FmtReal(eps),
				),
			)
		}

		times, hasTimes := cluster.csReader.getCurrentTimestamps().Get()
		lagIsHigh := hasTimes && times.Lag() > lagWarnThreshold

		saturation := cluster.csReader.getBufferSaturation()
		saturationIsHigh := saturation > saturationWarnThreshold

		loggingDebug := verifier.logger.Debug().Enabled()

		if cmp.Or(lagIsHigh, loggingDebug) {
			lag := times.Lag()

			logPieces = append(
				logPieces,
				lo.Ternary(
					lag == 0,
					"no lag",
					fmt.Sprintf(
						"lagging by %s",
						reportutils.DurationToHMS(lag),
					),
				),
			)
		}

		if cmp.Or(saturationIsHigh, loggingDebug) {
			logPieces = append(
				logPieces,
				lo.Ternary(
					saturation == 0,
					"buffer is empty",
					fmt.Sprintf(
						"buffer %s%% full",
						reportutils.FmtReal(100*saturation),
					),
				),
			)
		}

		fmt.Fprintf(
			builder,
			"%s reader: %s\n",
			cluster.title,
			strings.Join(logPieces, "; "),
		)

		if !cluster.lastRecheckedOpTime.IsZero() {
			fmt.Fprintf(
				builder,
				"    Latest rechecked write’s timestamp: %d/%d\n",
				cluster.lastRecheckedOpTime.T,
				cluster.lastRecheckedOpTime.I,
			)
		}

		fmt.Fprintf(
			builder,
			"    Writes this generation: %s\n",
			eventsDescr,
		)

		if lagIsHigh {
			fmt.Fprint(
				builder,
				"    ⚠️ Lag is excessive. Verification may fail. See documentation.\n",
			)
		}

		if saturationIsHigh {
			fmt.Fprint(
				builder,
				"    ⚠️ Buffer almost full. Metadata writes are too slow. See documentation.\n",
			)
		}

		// We only print event breakdowns for the source because we assume that
		// events on the destination will largely mirror the source’s.
		if totalEvents > 0 && cluster.csReader == verifier.srcChangeReader {
			reverseSortedNamespaces := slices.Collect(maps.Keys(nsTotals))
			sort.Slice(
				reverseSortedNamespaces,
				func(i, j int) bool {
					return nsTotals[reverseSortedNamespaces[i]] > nsTotals[reverseSortedNamespaces[j]]
				},
			)

			// Only report the busiest namespaces.
			if len(reverseSortedNamespaces) > changeEventsTableMaxSize {
				reverseSortedNamespaces = reverseSortedNamespaces[:changeEventsTableMaxSize]
			}

			eventsTable = tablewriter.NewWriter(builder)
			eventsTable.SetHeader([]string{"Namespace", "Insert", "Update", "Replace", "Delete", "Total"})

			for _, ns := range reverseSortedNamespaces {
				curNsStats := nsStats[ns]

				eventsTable.Append(
					append(
						[]string{ns},
						reportutils.FmtReal(curNsStats.Insert),
						reportutils.FmtReal(curNsStats.Update),
						reportutils.FmtReal(curNsStats.Replace),
						reportutils.FmtReal(curNsStats.Delete),
						reportutils.FmtReal(curNsStats.Total()),
					),
				)
			}
		}
	}

	if eventsTable != nil {
		fmt.Fprint(builder, "\nSource’s most frequently-changing namespaces:\n")

		eventsTable.Render()
	}

	return totalEventsForBothClusters
}

func (verifier *Verifier) getPerNamespaceWorkerStats() map[string][]WorkerStatus {
	wsmap := verifier.workerTracker.Load()

	retMap := map[string][]WorkerStatus{}

	for _, workerStats := range wsmap {
		if workerStats.TaskID == nil {
			continue
		}

		retMap[workerStats.Namespace] = append(
			retMap[workerStats.Namespace],
			workerStats,
		)
	}

	return retMap
}

func (verifier *Verifier) printWorkerStatus(builder *strings.Builder, now time.Time) {
	var tableRows [][]string

	wsmap := verifier.workerTracker.Load()

	activeThreadCount := 0
	for w := range verifier.numWorkers {
		if wsmap[w].TaskID == nil {
			continue
		}

		activeThreadCount++

		var taskIdStr string

		switch id := wsmap[w].TaskID.(type) {
		case bson.ObjectID:
			theBytes, _ := id.MarshalText()

			taskIdStr = string(theBytes)
		default:
			taskIdStr = fmt.Sprintf("%s", wsmap[w].TaskID)
		}

		var detail string
		if wsmap[w].TaskType == tasks.VerifyDocuments {
			detail = fmt.Sprintf(
				"%s documents (%s)",
				reportutils.FmtReal(wsmap[w].SrcDocCount),
				reportutils.FmtBytes(wsmap[w].SrcByteCount),
			)
		}

		tableRows = append(
			tableRows,
			[]string{
				reportutils.FmtReal(w),
				wsmap[w].Namespace,
				taskIdStr,
				reportutils.DurationToHMS(now.Sub(wsmap[w].StartTime)),
				detail,
			},
		)
	}

	fmt.Fprintf(builder, "\nWorker thread details:\n")

	table := tablewriter.NewWriter(builder)
	table.SetHeader([]string{"Thread #", "Namespace", "Task", "Time Elapsed", "Detail"})
	table.AppendBulk(tableRows)

	table.Render()
}
