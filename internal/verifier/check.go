package verifier

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/10gen/migration-verifier/contextplus"
	"github.com/10gen/migration-verifier/internal/logger"
	"github.com/10gen/migration-verifier/internal/retry"
	"github.com/10gen/migration-verifier/internal/verifier/api"
	"github.com/10gen/migration-verifier/internal/verifier/compare"
	"github.com/10gen/migration-verifier/internal/verifier/tasks"
	"github.com/10gen/migration-verifier/mslices"
	"github.com/10gen/migration-verifier/msync"
	mapset "github.com/deckarep/golang-set/v2"
	"github.com/goaux/timer"
	"github.com/mongodb-labs/migration-tools/bsontools"
	"github.com/pkg/errors"
	"github.com/samber/lo"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"golang.org/x/sync/errgroup"
)

type GenerationStatus string

const (
	Gen0MetadataAnalysisComplete GenerationStatus = "gen0_metadata_analysis_complete"
	GenerationInProgress         GenerationStatus = "inprogress"
	GenerationComplete           GenerationStatus = "complete"

	findTaskTimeWarnThreshold = 5 * time.Second
)

var (
	failedStatuses = mapset.NewSet(
		tasks.Failed,
		tasks.MetadataMismatch,
	)

	ChangeReaderOpts = mslices.Of(
		ChangeReaderOptChangeStream,
		ChangeReaderOptOplog,
	)
)

// StartCheck runs a check in the background. It fails with
// api.ErrCheckInProgress if a check is already running. If the check fails,
// reportErr is called with the error.
func (verifier *Verifier) StartCheck(
	ctx context.Context,
	reportErr func(error),
	filter bson.D,
) error {
	// Claim the check before returning, so that a second call fails rather
	// than racing this one.
	release := verifier.claimCheck()

	if release == nil {
		return api.ErrCheckInProgress
	}

	profileCtx, stopProfile := contextplus.WithCancelCause(ctx)

	verifier.MaybeStartPeriodicHeapProfileCollection(profileCtx)

	go func() {
		defer release()

		err := verifier.runClaimedCheck(ctx, filter)

		if err != nil && ctx.Err() == nil {
			verifier.logger.Error().
				Int("generation", verifier.generation).
				Err(err).
				Msg("Check failed.")

			reportErr(fmt.Errorf("check failed in generation %d: %w", verifier.generation, err))
		}

		stopProfile(err)
	}()

	return nil
}

func (verifier *Verifier) CheckWorker(ctxIn context.Context) error {
	generation := verifier.generation

	genStartReport := startReport()
	fmt.Fprintf(genStartReport, "Starting check generation %d\n\n", generation)
	genStartReport.WriteString("Gathering collection metadata …\n")

	verifier.writeStringBuilder(genStartReport)

	eg, egCtx := contextplus.ErrGroup(ctxIn)

	// This channel notifies the threads that the generation is done. We do
	// this rather than cancel a context for 2 reasons:
	// - Allow all blocking operations to finish gracefully rather than
	//   returning an error.
	// - Avoid “context canceled” errors everywhere, which clutter the logs.
	//   (Or, clutter the code with special-case handling to avoid logging.)
	generationDone := make(chan struct{})

	// If the change reader fails, everything should stop.
	eg.Go(func() error {
		select {
		case <-verifier.changeHandlingErr.Ready():
			return errors.Wrap(
				verifier.changeHandlingErr.Get(),
				verifier.dstChangeReader.String(),
			)
		case <-generationDone:
			return nil
		case <-egCtx.Done():
			return egCtx.Err()
		}
	})

	// Start the worker threads.
	for i := range verifier.numWorkers {
		eg.Go(func() error {
			return errors.Wrapf(
				verifier.work(egCtx, generationDone, i),
				"worker %d failed",
				i,
			)
		})

		_ = timer.Sleep(ctxIn, 10*time.Millisecond)
	}

	eg.Go(func() error {
		for {
			timer := time.NewTimer(30 * time.Second)

			select {
			case <-egCtx.Done():
				return egCtx.Err()
			case <-generationDone:
				return nil
			case <-timer.C:
				verifier.PrintVerificationSummary(egCtx, GenerationInProgress)
			}
		}
	})

	eg.Go(func() error {
		for {
			verificationStatus, err := verifier.GetVerificationStatus(egCtx)
			if err != nil {
				return errors.Wrapf(
					err,
					"failed to retrieve status of generation %d's tasks",
					generation,
				)
			}

			verifier.logger.Debug().
				Any("taskCountsByStatus", verificationStatus).
				Send()

			// The generation continues as long as >=1 task for this generation is
			// “added” or “pending”.
			if verificationStatus.AddedTasks > 0 || verificationStatus.ProcessingTasks > 0 {
				_ = timer.Sleep(egCtx, verifier.verificationStatusCheckInterval)
			} else {
				verifier.logger.Debug().
					Int("generation", generation).
					Msg("No pending tasks remain for this generation. Signaling worker threads to finish.")

				close(generationDone)

				return nil
			}
		}
	})

	if err := eg.Wait(); err != nil {
		return errors.Wrapf(
			err,
			"check generation %d failed",
			generation,
		)
	}

	verifier.logger.Debug().
		Int("generation", generation).
		Msg("Check generation finished.")

	verifier.PrintVerificationSummary(ctxIn, GenerationComplete)

	return nil
}

// claimCheck marks a check as running. It returns a function to release the
// claim, or nil if a check is already running.
func (verifier *Verifier) claimCheck() func() {
	if verifier.running.CompareAndSwap(false, true) {
		return func() {
			// Record idle while still holding the claim. Otherwise a new
			// check could claim the verifier and record its phase first.
			verifier.getMetrics().recordPhase(context.Background(), Idle)
			verifier.running.Store(false)
		}
	}

	return nil
}

// CheckDriver runs a check and returns when it finishes. If a check is already
// running, it does nothing.
func (verifier *Verifier) CheckDriver(ctx context.Context, filter bson.D, testChan ...chan struct{}) error {
	release := verifier.claimCheck()
	if release == nil {
		verifier.logger.Info().Msg("Verifier already checking the collections")
		return nil
	}

	defer release()

	return verifier.runClaimedCheck(ctx, filter, testChan...)
}

// runClaimedCheck runs a check that claimCheck has claimed.
func (verifier *Verifier) runClaimedCheck(
	ctx context.Context,
	filter bson.D,
	testChan ...chan struct{},
) error {
	lo.Assert(verifier.running.Load(), "must be running")

	verifier.mux.Lock()
	verifier.globalFilter = filter

	var err error
	if verifier.startClean {
		verifier.logger.Info().Msg("Dropping old verifier metadata")
		err = verifier.verificationDatabase().Drop(ctx)
		if err != nil {
			verifier.mux.Unlock()
			return errors.Wrap(err, "dropping metadata")
		}
	} else {
		genOpt, err := verifier.readGeneration(ctx)
		if err != nil {
			verifier.mux.Unlock()
			return errors.Wrap(err, "reading generation from metadata")
		}

		if gen, has := genOpt.Get(); has {
			verifier.generation = gen
			verifier.logger.Info().
				Int("generation", verifier.generation).
				Msg("Resuming in-progress verification.")
		} else {
			verifier.logger.Info().Msg("Starting new verification.")
		}
	}

	verifier.getMetrics().recordGeneration(ctx, verifier.generation)
	verifier.getMetrics().recordPhase(ctx, verifier.getPhaseWhileLocked())

	// Now that we’ve initialized verifier.generation we can
	// start the change readers.
	err = verifier.initializeChangeReaders()
	if err != nil {
		verifier.mux.Unlock()
		return err
	}

	err = retry.New().WithCallback(
		func(ctx context.Context, _ *retry.FuncInfo) error {
			err = verifier.AddMetaIndexes(ctx)
			if err != nil {
				return errors.Wrap(err, "adding metadata indexes")
			}

			err = verifier.ResetInProgressTasks(ctx)
			if err != nil {
				return errors.Wrap(err, "resetting in-progress tasks")
			}

			err = verifier.recallLastRecheckedOpTimes(ctx)
			if err != nil {
				return errors.Wrap(err, "recalling last-rechecked optimes")
			}

			return nil
		},
		"setting up verifier metadata",
	).Run(ctx, verifier.logger)
	if err != nil {
		verifier.mux.Unlock()
		return err
	}

	verifier.logger.Debug().Msg("Starting Check")

	if err := verifier.startChangeHandling(ctx); err != nil {
		verifier.mux.Unlock()
		return err
	}

	err = verifier.CreateInitialTasksIfNeeded(ctx)
	if err != nil {
		verifier.mux.Unlock()
		return err
	}

	verifier.generationStartTime = time.Now()

	// Now enter the multi-generational steady check state
	for {
		err = retry.New().WithCallback(
			func(ctx context.Context, _ *retry.FuncInfo) error {
				return verifier.persistGenerationWhileLocked(ctx)
			},
			"persisting generation (%d)",
			verifier.generation,
		).Run(ctx, verifier.logger)
		if err != nil {
			verifier.mux.Unlock()
			return errors.Wrapf(err, "failed to persist generation (%d)", verifier.generation)
		}
		verifier.mux.Unlock()

		err := verifier.CheckWorker(ctx)
		if err != nil {
			return err
		}

		// we will only coordinate when the number of channels is exactly 2.
		// * Channel 0 informs the test of a generation bounary.
		// * Block until the test (via channel 1) tells us to do the
		//   next generation.
		if len(testChan) == 2 {

			verifier.logger.Debug().
				Msg("Telling test about generation boundary.")
			testChan[0] <- struct{}{}

			verifier.logger.Debug().
				Msg("Awaiting test's signal to continue.")
			<-testChan[1]

			verifier.logger.Debug().
				Msg("Received test's signal. Continuing.")
		}
		time.Sleep(verifier.generationPauseDelay)
		verifier.mux.Lock()
		if verifier.lastGeneration {
			verifier.getMetrics().recordGenerationDuration(
				ctx,
				verifier.generation,
				time.Since(verifier.generationStartTime),
			)

			verifier.mux.Unlock()

			verifier.logger.Debug().
				Int("generation", verifier.generation).
				Msg("Final generation done.")

			return nil
		}
		// TODO: wait here until writesOff is hit or enough time has passed, so we don't spin
		// doing empty rechecks.

		// possible issue: turning the writes off at the exact same time a new iteration starts
		// will result in an extra iteration. The odds of this are lower and the user should be
		// paying attention. Also, this should not matter too much because any failures will be
		// caught again on the next iteration.
		if verifier.writesOff {
			verifier.logger.Debug().
				Msg("Waiting for change handling to finish.")

			// It's necessary to wait for the change reader to finish before incrementing the
			// generation number, or the last changes will not be checked.
			verifier.mux.Unlock()

			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-verifier.changeHandlingErr.Ready():
				err := verifier.changeHandlingErr.Get()
				if err != nil {
					return errors.Wrap(err, "handling change events")
				}

				verifier.logger.Debug().
					Msg("Change handling finished.")
			}

			verifier.mux.Lock()
			verifier.lastGeneration = true
		}

		generationDuration := time.Since(verifier.generationStartTime)
		verifier.getMetrics().recordGenerationDuration(ctx, verifier.generation, generationDuration)

		if verifier.getPhaseWhileLocked() == Recheck {
			verifier.recheckDurations.Push(generationDuration)
		}

		// Increment the in-memory generation so that the change readers will
		// mark rechecks for the next generation. For example, if we just
		// finished generation 2, the change readers need to mark generation 3
		// on enqueued rechecks. Meanwhile, generation 3’s recheck tasks will
		// derive from rechecks enqueued during generation 2.
		verifier.generation++
		verifier.generationStartTime = time.Now()
		verifier.getMetrics().recordGeneration(ctx, verifier.generation)
		verifier.getMetrics().recordPhase(ctx, verifier.getPhaseWhileLocked())
		verifier.srcChangeReader.getEventRecorder().Reset()
		verifier.dstChangeReader.getEventRecorder().Reset()

		// Because API callers expect no tasks when there are no mismatches and
		// no change events, we need to avoid creating a recheck task unless
		// there is actually something to recheck.
		err = verifier.ensureCreateRecheckTaskIfNeeded(ctx)
		if err != nil {
			return errors.Wrapf(err, "create generation %d’s create-rechecks task", verifier.generation)
		}
	}
}

func (verifier *Verifier) recallLastRecheckedOpTimes(ctx context.Context) error {
	curGen := verifier.generation

	if curGen == 0 {
		return nil
	}

	eg, egCtx := contextplus.ErrGroup(ctx)

	for _, matrix := range []struct {
		tsGuard *msync.DataGuard[bson.Timestamp]
		tsName  string
	}{
		{verifier.srcLastRecheckedTS, compare.SrcTimestampField},
		{verifier.dstLastRecheckedTS, compare.DstTimestampField},
	} {
		eg.Go(func() error {
			res := verifier.verificationTaskCollection().FindOne(
				egCtx,
				bson.D{
					{"generation", bson.D{{"$gt", 0}}},
					{"type", tasks.VerifyDocuments},
					{"status", bson.D{{"$in", mslices.Of(
						tasks.Completed,
						tasks.Failed,
					)}}},
					{matrix.tsName, bson.D{{"$type", "timestamp"}}},
				},
				options.FindOne().
					SetSort(
						bson.D{
							{matrix.tsName, -1},
						},
					).
					SetProjection(bson.D{{matrix.tsName, 1}}),
			)

			raw, err := res.Raw()

			if errors.Is(err, mongo.ErrNoDocuments) {
				return nil
			}

			if err != nil {
				return err
			}

			ts, err := bsontools.RawLookup[bson.Timestamp](raw, matrix.tsName)
			if err != nil {
				return err
			}

			matrix.tsGuard.Store(func(_ bson.Timestamp) bson.Timestamp {
				return ts
			})

			return nil
		})
	}

	return eg.Wait()
}

// startChangeHandling starts the goroutines that read changes
// from the source & destination and that persist those changes
// to the metadata.
//
// As part of this, it sets the change readers’ start timestamps.
// (It blocks until those are set.)
func (verifier *Verifier) startChangeHandling(ctx context.Context) error {
	changeReaderGroup, groupCtx := contextplus.ErrGroup(ctx)
	for _, changeReader := range mslices.Of(verifier.srcChangeReader, verifier.dstChangeReader) {
		if changeReader.isRunning() {
			verifier.logger.Debug().Msgf("Check: %s already running.", changeReader)
		} else {
			verifier.logger.Debug().Msgf("%s not running; starting …", changeReader)

			err := changeReader.start(groupCtx, changeReaderGroup)
			if err != nil {
				return errors.Wrapf(err, "failed to start %s", changeReader)
			}
			changeReaderGroup.Go(func() error {
				return verifier.RunChangeEventPersistor(groupCtx, changeReader)
			})
		}
	}

	changeHandlingErr := verifier.changeHandlingErr

	select {
	case <-changeHandlingErr.Ready():
		panic("change handling already started")
	default:
	}

	go func() {
		changeHandlingErr.Set(changeReaderGroup.Wait())
	}()

	return nil
}

func (verifier *Verifier) setupAllNamespaceList(ctx context.Context) error {
	// We want to check all user collections on both source and dest.
	srcNamespaces, err := ListAllUserNamespaces(ctx, verifier.logger, verifier.srcClient, verifier.metaDBName)
	if err != nil {
		return errors.Wrap(err, "failed to list source collections")
	}

	dstNamespaces, err := ListAllUserNamespaces(ctx, verifier.logger, verifier.dstClient, verifier.metaDBName)
	if err != nil {
		return errors.Wrap(err, "failed to list destination collections")
	}

	srcMap := map[string]bool{}
	for _, ns := range srcNamespaces {
		srcMap[ns] = true
	}
	for _, ns := range dstNamespaces {
		if !srcMap[ns] {
			srcNamespaces = append(srcNamespaces, ns)
		}
	}
	verifier.logger.Debug().
		Strs("srcNamespaces", srcNamespaces).
		Msg("Namespaces to verify.")

	// In verifyAll mode, we do not support collection renames, so src and dest lists are the same.
	verifier.srcNamespaces = srcNamespaces
	verifier.dstNamespaces = srcNamespaces
	return nil
}

func (verifier *Verifier) CreateInitialTasksIfNeeded(ctx context.Context) error {
	// If we don't know the src namespaces, we're definitely not the primary task.
	if !verifier.verifyAll {
		if len(verifier.srcNamespaces) == 0 {
			return nil
		}
		if len(verifier.dstNamespaces) == 0 {
			verifier.dstNamespaces = verifier.srcNamespaces
		}
		if len(verifier.srcNamespaces) != len(verifier.dstNamespaces) {
			return errors.Errorf(
				"source has %d namespace(s), but destination has %d (they must match)",
				len(verifier.srcNamespaces),
				len(verifier.dstNamespaces),
			)
		}
	}
	isPrimary, err := verifier.CreatePrimaryTaskIfNeeded(ctx)
	if err != nil {
		return errors.Wrap(err, "creating primary task")
	}
	if !isPrimary {
		verifier.logger.Info().Msg("Primary task already existed; skipping setup")
		return nil
	}
	if verifier.verifyAll {
		err := verifier.setupAllNamespaceList(ctx)
		if err != nil {
			return errors.Wrap(err, "creating namespace list")
		}
	}
	for _, src := range verifier.srcNamespaces {
		_, err := verifier.InsertCollectionVerificationTask(ctx, src)
		if err != nil {
			return errors.Wrapf(
				err,
				"failed to insert collection verification task for namespace %#q",
				src,
			)
		}
	}

	verifier.gen0PendingCollectionTasks.Store(int32(len(verifier.srcNamespaces)))

	err = verifier.UpdatePrimaryTaskComplete(ctx)
	if err != nil {
		return err
	}
	return nil
}

// FetchFailedAndIncompleteTasks returns the given generation’s failed tasks
// of the given types, and the number of such tasks that are incomplete.
func FetchFailedAndIncompleteTasks(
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
		func(ctx context.Context, _ *retry.FuncInfo) error {
			// Discard any results from a prior, failed attempt.
			failedTasks = nil

			eg, ctx := errgroup.WithContext(ctx)

			eg.Go(func() error {
				cur, err := coll.Find(
					ctx,
					append(
						slices.Clone(baseFilter),
						bson.E{"status", bson.D{{"$in", failedStatuses.ToSlice()}}},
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
							append(failedStatuses.ToSlice(), tasks.Completed),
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

// work is the logic for an individual worker thread.
func (verifier *Verifier) work(
	ctx context.Context,
	finished <-chan struct{},
	workerNum int,
) error {
	verifier.logger.Debug().
		Int("workerNum", workerNum).
		Msg("Worker started.")

	defer verifier.logger.Debug().
		Int("workerNum", workerNum).
		Msg("Worker finished.")

	for {
		startedFind := time.Now()

		taskOpt, err := verifier.FindNextVerifyTaskAndUpdate(ctx)
		if err != nil {
			return errors.Wrap(
				err,
				"failed to seek next task",
			)
		}

		elapsed := time.Since(startedFind)
		verifier.getMetrics().recordFindTaskDuration(ctx, elapsed)

		if elapsed > findTaskTimeWarnThreshold {
			verifier.logger.Warn().
				Int("workerNum", workerNum).
				Stringer("elapsed", elapsed).
				Msg("This worker just queried for the next available task. That query took longer than expected. The metadata database may be under excess load.")
		}

		task, gotTask := taskOpt.Get()
		if !gotTask {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-finished:
				return nil
			case <-time.After(verifier.workerSleepDelay):
				continue
			}
		}

		err = verifier.processAnyTask(ctx, workerNum, task)
		if err != nil {
			return err
		}

		if task.Type == tasks.VerifyCollection && task.Generation == 0 {
			newVal := verifier.gen0PendingCollectionTasks.Add(-1)
			if newVal == 0 {
				verifier.PrintVerificationSummary(ctx, Gen0MetadataAnalysisComplete)
			}
		}
	}
}

func (verifier *Verifier) processAnyTask(
	ctx context.Context,
	workerNum int,
	task tasks.Task,
) error {
	verifier.workerTracker.Set(workerNum, task)
	defer verifier.workerTracker.Unset(workerNum)

	// This retryer is special because it retries an entire task. That can
	// take a long time, so we configure this retryer with no time limit and
	// a max attempt limit of 5 (arbitrary) to prevent infinite retries.
	return retry.New().
		WithoutTimeLimit().
		WithMaxAttempts(5).
		WithCallback(
			func(ctx context.Context, fi *retry.FuncInfo) error {
				// This is useless, but also harmless, for recheck-queue tasks:
				verifier.clearMismatchesIfRetryingTask(
					ctx,
					workerNum,
					task,
					fi.GetAttemptNumber(),
				)

				switch task.Type {
				case tasks.VerifyCollection:
					return verifier.ProcessCollectionVerificationTask(ctx, workerNum, task)
				case tasks.PartitionIDRange:
					return verifier.ProcessPartitionIDRangeTask(ctx, workerNum, task)
				case tasks.VerifyDocuments:
					_, err := verifier.ProcessVerifyTask(ctx, workerNum, task)
					return err
				case tasks.ProcessRecheckQueue:
					return verifier.processCreateRechecksTask(ctx, task)
				default:
					panic("Unknown verification task type: " + task.Type)
				}
			},
			"process %#q task %#q",
			task.Type,
			task.PrimaryKey,
		).Run(ctx, verifier.logger)
}

func (verifier *Verifier) clearMismatchesIfRetryingTask(
	ctx context.Context,
	workerNum int,
	task tasks.Task,
	attemptNumber int,
) {
	if attemptNumber == 0 {
		return
	}

	verifier.logger.Info().
		Int("workerNum", workerNum).
		Any("task", task.PrimaryKey).
		Int("attemptNumber", attemptNumber).
		Msg("Clearing mismatches before retrying task.")

	err := clearMismatchesForTask(
		ctx,
		verifier.verificationDatabase(),
		task,
	)
	if err != nil {
		verifier.logger.Warn().
			Err(err).
			Any("task", task.PrimaryKey).
			Msg("Failed to clear mismatches before retrying task. You may see duplicate mismatches.")
	}
}

func (verifier *Verifier) processCreateRechecksTask(
	ctx context.Context,
	task tasks.Task,
) error {
	// Generation of recheck tasks can partial-fail. The following will
	// cause a full redo in that case, which is inefficient but simple.
	// Such failures seem unlikely anyhow.
	err := retry.New().WithCallback(
		func(ctx context.Context, fi *retry.FuncInfo) error {
			return verifier.GenerateRecheckTasks(ctx, fi)
		},
		"generating recheck tasks",
	).Run(ctx, verifier.logger)
	if err != nil {
		return err
	}

	task.Status = tasks.Completed

	err = verifier.UpdateVerificationTask(ctx, &task)
	if err != nil {
		return errors.Wrapf(
			err,
			"failed to persist task %s's new status (%#q)",
			task.PrimaryKey,
			task.Status,
		)
	}

	// At this point another worker thread may cancel the generation’s context,
	// which will cause the drop command below to fail spuriously. It’s not
	// really worth fixing.

	// NB: This must happen *after* we persist the task as completed.
	// Otherwise Verifier could crash then, on restart, neglect to create all
	// the needed recheck tasks.
	err = verifier.DropCurrentGenRecheckQueue(ctx)
	if err != nil {
		verifier.logger.Warn().
			Err(err).
			Msg("Failed to clear out old recheck docs. (This is probably unimportant.)")
	}

	return nil
}

func (v *Verifier) initializeChangeReaders() error {
	v.logger.Info().Msg("Starting change readers.")

	switch v.srcChangeReaderMethod {
	case ChangeReaderOptOplog:
		v.srcChangeReader = v.newOplogReader(
			v.srcNamespaces,
			src,
			v.srcClient,
			*v.srcClusterInfo,
		)
	case ChangeReaderOptChangeStream:
		v.srcChangeReader = v.newChangeStreamReader(
			v.srcNamespaces,
			src,
			v.srcClient,
			*v.srcClusterInfo,
		)
	default:
		return fmt.Errorf("bad source change reader: %#q", v.srcChangeReaderMethod)
	}

	switch v.dstChangeReaderMethod {
	case ChangeReaderOptOplog:
		v.dstChangeReader = v.newOplogReader(
			v.dstNamespaces,
			dst,
			v.dstClient,
			*v.dstClusterInfo,
		)
	case ChangeReaderOptChangeStream:
		v.dstChangeReader = v.newChangeStreamReader(
			v.dstNamespaces,
			dst,
			v.dstClient,
			*v.dstClusterInfo,
		)
	default:
		return fmt.Errorf("bad destination change reader: %#q", v.dstChangeReaderMethod)
	}

	if err := v.getMetrics().observeChangeReaders(v.srcChangeReader, v.dstChangeReader); err != nil {
		return fmt.Errorf("observing change readers for metrics: %w", err)
	}

	return nil
}
