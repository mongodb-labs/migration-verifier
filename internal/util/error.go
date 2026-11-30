package util

import (
	"context"
	stderrors "errors"
	"io"
	"net"
	"strings"

	"github.com/10gen/migration-verifier/internal/logger"
	"github.com/10gen/migration-verifier/mmongo"
	mapset "github.com/deckarep/golang-set/v2"
	"github.com/pkg/errors"
	"github.com/rs/zerolog"
	"github.com/samber/lo"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/topology"
)

// If we need to refer to more codes outside of this code, for example to add
// additional codes to the retryer, make sure to add the codes here instead of
// just using bare integers. In the future, it might make sense to use a
// `ErrorCode` newtype, but that requires a more invasive change to everything
// that uses error codes.
const (
	LockFailedErrCode              = 107
	SampleTooManyDuplicatesErrCode = 28799
	CursorKilledErrCode            = 237
	DuplicateKeyErrCode            = 11000
	KeyNotFoundErrCode             = 211
	InvalidOptionsErrCode          = 72
)

//
// Helpers for common server errors that mongosync encounters. All server error codes can be found at:
// https://github.com/mongodb/mongo/blob/12fc3ef71b375ce012ad639ee1adfed555819503/src/mongo/base/error_codes.yml
//

// IsHTTPClientTimeoutError returns true if this error is a http client timeout error.
func IsHTTPClientTimeoutError(err error) bool {
	return strings.Contains(err.Error(), "Client.Timeout exceeded while awaiting headers")
}

// IsDuplicateKeyError returns true if this error is a DuplicateKeyError.
func IsDuplicateKeyError(err error) bool {
	return mongo.IsDuplicateKeyError(err)
}

// IsIndexConflictError returns true if this is an IndexConflictError.
//
// IndexOptionsConflict = 85
// IndexKeySpecsConflict = 86
func IsIndexConflictError(err error) bool {
	code := GetErrorCode(err)
	return code == 85 || code == 86
}

// IsIndexNotFoundError returns true if this is an IndexNotFoundError.
//
// IndexNotFound = 27
func IsIndexNotFoundError(err error) bool {
	return GetErrorCode(err) == 27
}

// IsNamespaceExistsError returns true if this is a NamespaceExistsError.
func IsNamespaceExistsError(err error) bool {
	code := GetErrorCode(err)
	// TODO (REP-942): Remove error 17399 once SERVER-64416 is fixed in all supported server versions.
	return code == 48 || code == 17399
}

// IsNamespaceNotFoundError returns true if this is a NamspaceNotFoundError.
func IsNamespaceNotFoundError(err error) bool {
	return GetErrorCode(err) == 26
}

// IsOptionNotSupportedOnView returns true if this is a OptionNotSupportedOnViewError.
func IsOptionNotSupportedOnView(err error) bool {
	return GetErrorCode(err) == 167
}

// IsNoDocumentsError returns true if this is a ErrNoDocuments.
func IsNoDocumentsError(err error) bool {
	return err == mongo.ErrNoDocuments
}

// IsFailedToParseError returns true if this is a FailedToParseError.
func IsFailedToParseError(err error) bool {
	return GetErrorCode(err) == 9
}

// IsContextCanceledError returns true if this is a Context Canceled error.
func IsContextCanceledError(err error) bool {
	return errors.Is(err, context.Canceled)
}

func isRetryablePoolError(err error) bool {
	// NB: driver.RetryablePoolError isn’t actually an error.
	type retryablePoolError interface {
		driver.RetryablePoolError
		error
	}

	rerr, ok := stderrors.AsType[retryablePoolError](err)
	return ok && rerr.Retryable()
}

func hasFailedToSatisfyReadPreferenceError(err error) bool {
	srvErr, ok := stderrors.AsType[mongo.ServerError](err)
	return ok && srvErr != nil && srvErr.HasErrorCode(133)
}

func isServerSelectionError(err error) bool {
	_, ok := stderrors.AsType[topology.ServerSelectionError](err)
	return ok
}

func isConnectionError(err error) bool {
	if connErr, ok := stderrors.AsType[topology.ConnectionError](err); ok {
		// Network errors are usually wrapped inside ConnectionError instead of being at top-level.
		return isNetworkError(connErr.Wrapped)
	}

	return false
}

// IsTransientError returns true if this is an error that is reconnectable and can be retried.
func IsTransientError(err error) bool {
	if err == nil {
		return false
	}

	if IsContextCanceledError(err) {
		return false
	}

	// All w:majority write concern errors are retryable.
	if _, ok := stderrors.AsType[mongo.WriteConcernError](err); ok {
		return true
	}

	// Retry on network errors, e.g. no reachable servers,
	// connection reset by peer, operation timed out, etc.
	if isNetworkError(err) {
		return true
	}

	if isConnectionError(err) {
		return true
	}

	if hasTransientErrorCode(err) {
		return true
	}

	if hasTransientErrorLabel(err) {
		return true
	}

	if isRetryablePoolError(err) {
		return true
	}

	if isServerSelectionError(err) {
		return true
	}

	if hasFailedToSatisfyReadPreferenceError(err) {
		return true
	}

	if isStaleReadConcernError(err) {
		return true
	}

	return false
}

// This happens when a read concern has a stale `afterClusterTime` (i.e.,
// a session’s operation time) but the request didn’t include a $clusterTime
// (session cluster time). It indicates that the `afterClusterTime` was ahead
// of the mongod that processed the request. This is probably a delta of a few
// seconds at most, so it’s retryable.
func isStaleReadConcernError(err error) bool {
	codes := mongo.ErrorCodes(err)
	if len(codes) != 1 {
		return false
	}

	if codes[0] != InvalidOptionsErrCode {
		return false
	}

	srvErr, ok := stderrors.AsType[mongo.ServerError](err)
	if !ok {
		return false
	}

	return srvErr.HasErrorMessage("readConcern") &&
		srvErr.HasErrorMessage("afterClusterTime") &&
		srvErr.HasErrorMessage("clusterTime")
}

// errorChainHasMessage checks if any error in the chain has the exact message.
// It handles both single wrapped errors and errors that wrap multiple errors (Go 1.20+).
func errorChainHasMessage(err error, message string) bool {
	for err != nil {
		if err.Error() == message {
			return true
		}

		// Handle errors that implement Unwrap() []error, such as fmt.Errorf("%w: %w", ...).
		if unwrappedSlice, ok := err.(interface{ Unwrap() []error }); ok {
			for _, unwrapped := range unwrappedSlice.Unwrap() {
				if errorChainHasMessage(unwrapped, message) {
					return true
				}
			}
			return false
		}

		// Handle single wrapped error
		err = stderrors.Unwrap(err)
	}
	return false
}

// isNetworkError returns true if this is a NetworkError.
func isNetworkError(err error) bool {
	// Connection errors from syscalls, connection reset by peer, etc.
	if _, ok := stderrors.AsType[net.Error](err); ok {
		return true
	}

	// XXX - some of these, especially the specific strings, may not be relevant, as they come
	// from old packages like the mgo driver. But we're not sure if they may surface from other
	// sources as well.
	if errors.Is(err, io.EOF) || errorChainHasMessage(err, "no reachable servers") || errorChainHasMessage(err, "Closed explicitly") {
		return true
	}

	// XXX - similarly, this comes from spacemonkeygo/openssl.
	if errors.Is(err, io.ErrUnexpectedEOF) || errorChainHasMessage(err, "connection closed") {
		return true
	}

	// Network errors from the driver
	return mongo.IsNetworkError(err)
}

// The below list was copied from mongosync.
// (Not every error code is known to happen in migration-verifier.)
var transientErrorCodes = mapset.NewSet(
	6, // HostUnreachable
	7, // HostNotFound

	// CursorNotFound sometimes happens due to inconsistencies
	// in the server’s sharding abstraction. See REP-2440.
	43, // CursorNotFound

	50, // MaxTimeMSExpired
	63, // OBSOLETE_StaleShardVersion
	64, // WriteConcernFailed

	// This seems to be possible if a shard is unavailable due
	// to an election. See REP-2926.
	70, // ShardNotFound

	89,    // NetworkTimeout
	90,    // CallbackCanceled
	91,    // ShutdownInProgress
	112,   // WriteConflict
	117,   // ConflictingOperationInProgress
	133,   // FailedToSatisfyReadPreference
	134,   // ReadConcernMajorityNotAvailableYet
	136,   // CappedPositionLost
	175,   // QueryPlanKilled
	187,   // LinearizableReadConcernError
	189,   // PrimarySteppedDown
	202,   // NetworkInterfaceExceededTimeLimit
	211,   // KeyNotFound
	251,   // NoSuchTransaction
	262,   // ExceededTimeLimit
	282,   // TransactionCoordinatorReachedAbortDecision
	290,   // TransactionExceededLifetimeLimitSeconds
	314,   // ObjectIsBusy
	317,   // ConnectionPoolExpired
	358,   // InternalTransactionNotSupported
	365,   // TemporarilyUnavailable
	384,   // ConnectionError
	402,   // ResourceExhausted
	406,   // MigrationBlockingOperationCoordinatorCleaningUp
	407,   // PooledConnectionAcquisitionExceededTimeLimit
	412,   // UpdatesStillPending
	9001,  // SocketException
	10107, // NotWritablePrimary
	11600, // InterruptedAtShutdown
	11601, // Interrupted
	11602, // InterruptedDueToReplStateChange
	12586, // BackgroundOperationInProgressForDatabase
	12587, // BackgroundOperationInProgressForNamespace
	13388, // StaleConfig
	13435, // NotPrimaryNoSecondaryOk
	13436, // NotPrimaryOrSecondary

	50915, // BackupCursorOpenConflictWithCheckpoint
	91331, // RemoteCommandFailed
)

// hasTransientErrorCode returns true if the error has one of a set of known-to-be-transient
// Mongo server error codes.
func hasTransientErrorCode(err error) bool {
	if GetErrorCode(err) == 0 {
		// The server may send "not master" without an error code.
		if strings.Contains(err.Error(), "not master") {
			return true
		}
	}

	// Now check whether any of the transient error codes appears
	// in the error.
	for code := range transientErrorCodes.Iter() {
		if mmongo.ErrorHasCode(err, code) {
			return true
		}
	}

	return false
}

// These labels come from the mongo source code at
// https://github.com/mongodb/mongo/blob/97900f2f11d0399cef7b36a2644eee3562f1ae41/src/mongo/db/error_labels.h. Note
// that the IsNetworkError() func already checks for the "NetworkError" label under the hood,
// so we don't need to include that here.
var transientErrorLabels = [3]string{
	"ResumableChangeStreamError",
	"RetryableWriteError",
	"TransientTransactionError",
}

// hasTransientErrorLabel returns true if the error is a mongo.ServerError with a label
// indicating a transient error.
func hasTransientErrorLabel(err error) bool {
	if err, ok := stderrors.AsType[mongo.ServerError](err); ok {
		for _, l := range transientErrorLabels {
			if err.HasErrorLabel(l) {
				return true
			}
		}
	}
	return false
}

// IsCollectionUUIDMismatchError returns true if this is a CollectionUUIDMismatchError.
func IsCollectionUUIDMismatchError(err error) bool {
	return GetErrorCode(err) == 361
}

// IsCommandNotSupportedOnViewError returns true if this is a CommandNotSupportedOnView error.
func IsCommandNotSupportedOnViewError(err error) bool {
	return GetErrorCode(err) == 166
}

// GetErrorCode returns the provided error’s top-level error code.
// It returns 0 if the error is nil or not one of the supported error types.
//
// CAUTION: Server errors can contain multiple errors, and inspecting just
// the top-level error code often doesn’t achieve proper error handling.
// Instead consider mongo.ServerError’s ErrorCodes() and HasErrorCode()
// methods.
func GetErrorCode(err error) int {
	if e, ok := stderrors.AsType[mongo.CommandError](err); ok {
		return int(e.Code)
	}

	if e, ok := stderrors.AsType[driver.Error](err); ok {
		return int(e.Code)
	}

	if e, ok := stderrors.AsType[driver.WriteCommandError](err); ok {
		for _, we := range e.WriteErrors {
			return int(we.Code)
		}
		if e.WriteConcernError != nil {
			return int(e.WriteConcernError.Code)
		}
		return 0
	}

	if e, ok := stderrors.AsType[driver.QueryFailureError](err); ok {
		codeVal, lookupErr := e.Response.LookupErr("code")
		if lookupErr == nil {
			code, _ := codeVal.Int32OK()
			return int(code)
		}
		return 0
	}

	if e, ok := stderrors.AsType[mongo.WriteError](err); ok {
		return e.Code
	}

	if e, ok := stderrors.AsType[mongo.BulkWriteError](err); ok {
		return e.Code
	}

	if e, ok := stderrors.AsType[mongo.WriteConcernError](err); ok {
		return e.Code
	}

	if e, ok := stderrors.AsType[mongo.WriteException](err); ok {
		for _, we := range e.WriteErrors {
			return GetErrorCode(we)
		}
		if e.WriteConcernError != nil {
			return e.WriteConcernError.Code
		}
		return 0
	}

	if e, ok := stderrors.AsType[mongo.BulkWriteException](err); ok {
		for _, ecase := range e.WriteErrors {
			return GetErrorCode(ecase)
		}
		if e.WriteConcernError != nil {
			return e.WriteConcernError.Code
		}
		return 0
	}

	return 0
}

// HasServerErrorMessage returns true if the error is a mongo ServerError and contains the specified
// error message.
func HasServerErrorMessage(err error, message string) bool {
	srvErr, ok := stderrors.AsType[mongo.ServerError](err)
	return ok && srvErr != nil && srvErr.HasErrorMessage(message)
}

// GetActualCollectionFromCollectionUUIDMismatchError returns the value of the `actualCollection`
// field in a CollectionUUIDMismatch server error. It must only be called on this error.
//
// We expect to get this error back in two cases:
//
//	(1) If a collection is renamed.
//	(2) If a collection is dropped.
//
// In case (1) the collection still exists, so we can look up the `actualCollection` field
// in the CollectionUUIDMismatch error to get the collection's current name.
//
// In case (2) the collection doesn't exist, so there will be no `actualCollection` field.
// We return an empty collection name here.
func GetActualCollectionFromCollectionUUIDMismatchError(logger *logger.Logger, err error) (string, error) {
	// XXX - commented out for now because we cannot call util functions from
	// this package (error) since util calls error.
	// Invariant(logger, IsCollectionUUIDMismatchError(err), "GetActualCollectionFromCollectionUUIDMismatchError must be called with a UUIDMismatchError, received %s", err)

	actualCollection, lookupErr := getErrorRaw(err).LookupErr("actualCollection")

	if actualCollection.Type == bson.TypeNull {
		return "", nil
	}

	actualCollectionString, ok := actualCollection.StringValueOK()

	if !ok {
		return "", errors.New("actualCollection must be a string, received " + actualCollection.Type.String())
	}

	return actualCollectionString, lookupErr
}

func getErrorRaw(err error) bson.Raw {
	// A normal command error.
	if e, ok := stderrors.AsType[mongo.CommandError](err); ok {
		return e.Raw
	}

	// A driver error.
	if e, ok := stderrors.AsType[driver.Error](err); ok {
		return bson.Raw(e.Raw)
	}

	// A write concern error.
	if e, ok := stderrors.AsType[mongo.WriteConcernError](err); ok {
		return e.Raw
	}

	// A single write error.
	if e, ok := stderrors.AsType[mongo.WriteError](err); ok {
		return e.Raw
	}

	// Errors with 1 or more write errors.
	// We return the first write error's Raw error.
	if e, ok := stderrors.AsType[driver.WriteCommandError](err); ok {
		for _, we := range e.WriteErrors {
			return getErrorRaw(we)
		}
		return nil
	}

	if e, ok := stderrors.AsType[mongo.WriteException](err); ok {
		for _, we := range e.WriteErrors {
			return getErrorRaw(we)
		}
		return nil
	}

	// A bulk write error, consisting
	// of a single write error.
	if e, ok := stderrors.AsType[mongo.BulkWriteError](err); ok {
		return e.Raw
	}

	// An error with 1 or more bulk write errors.
	// We return the first bulk write error's Raw error.
	if e, ok := stderrors.AsType[mongo.BulkWriteException](err); ok {
		for _, we := range e.WriteErrors {
			return getErrorRaw(we)
		}
		return nil
	}

	// No other known error types have Raw errors.
	return nil
}

// IsStaleClusterTimeError returns true if this is a StaleClusterTimeError.
func IsStaleClusterTimeError(err error) bool {
	return GetErrorCode(err) == 209
}

// If a BulkWrite comes back with no write concern error and a nonempty
// list of write errors, and all of the write errors are duplicate-key, then
// this returns nil. Otherwise it returns the given error.
func TolerateSimpleDuplicateKeyInBulk(
	logger *logger.Logger,
	docsCount int,
	err error,
) error {
	if err == nil {
		return nil
	}

	var writeCodes []int

	if bwe := (mongo.BulkWriteException{}); errors.As(err, &bwe) {
		if bwe.WriteConcernError == nil {
			writeCodes = lo.Map(
				bwe.WriteErrors,
				func(we mongo.BulkWriteError, _ int) int {
					return we.Code
				},
			)
		}
	} else if we := (mongo.WriteException{}); errors.As(err, &we) {
		if we.WriteConcernError == nil {
			writeCodes = lo.Map(
				we.WriteErrors,
				func(we mongo.WriteError, _ int) int {
					return we.Code
				},
			)
		}
	}

	codesSet := mapset.NewSet(writeCodes...)
	if codesSet.Cardinality() == 1 && writeCodes[0] == DuplicateKeyErrCode {
		// This will be fairly common since we now listen for change events
		// on both source & destination, so use trace level here, and don’t
		// do the logger calls at all unless the level warrants.
		if logger.GetLevel() <= zerolog.TraceLevel {
			logger.Trace().
				Int("documentsSubmitted", docsCount).
				Int("duplicates", len(writeCodes)).
				Msg("Ignoring duplicate key error on recheck inserts.")
		}

		err = nil
	}

	return err
}
