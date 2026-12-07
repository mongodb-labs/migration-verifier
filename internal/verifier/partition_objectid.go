package verifier

import (
	"context"

	"github.com/10gen/migration-verifier/internal/verifier/tasks"
	"github.com/samber/lo"
)

// ProcessPartitionObjectIDsTask processes a partitionObjectIDs task.
func (verifier *Verifier) ProcessPartitionObjectIDsTask(
	ctx context.Context,
	workerNum int,
	task tasks.Task,
) error {
	lo.Assertf(
		task.Type == tasks.PartitionObjectIDs,
		"task %v type should be %#q but is %#q",
		task.PrimaryKey,
		tasks.PartitionObjectIDs,
		task.Type,
	)

	return verifier.processIDPartitioningTask(ctx, workerNum, task)
}
