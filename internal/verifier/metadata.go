package verifier

// Metadata version history:
// 1: Defined metadata version.
// 2: Split failed-task discrepancies into separate collection.
// 3: Enqueued rechecks now reference the generation in which they’ll be
//    rechecked rather than the generation during which they were enqueued.
// 4: Use “changeReader” instead of “changeStream” collection name.
// 5: Metadata now stores source & destination change reader options.
//    Also track mismatch duration.
// 6: Mismatches now record `generation` and `taskType`. `task` is now `taskID`.
// 7: Task format changed slightly to distinguish expected vs. found docs.
//    The resume token also now stores change event counts.
// 8: Generation 0 partitions _id ranges in separate `partitionIDRange`
//    and `partitionObjectIDs` tasks. Their verify-documents tasks store
//    `parent_task_id`, as do partitionObjectIDs tasks that another
//    partitionObjectIDs task’s split (`oid_split`) creates.

const verifierMetadataVersion = 8
