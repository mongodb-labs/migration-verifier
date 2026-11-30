package tasks

// Copyright (C) MongoDB, Inc. 2020-present.
//
// Licensed under the Apache License, Version 2.0 (the "License"); you may
// not use this file except in compliance with the License. You may obtain
// a copy of the License at http://www.apache.org/licenses/LICENSE-2.0

import (
	"github.com/10gen/migration-verifier/internal/types"
	"github.com/10gen/migration-verifier/mslices"
	"github.com/mongodb-labs/migration-tools/option"
	"github.com/rs/zerolog"
	"go.mongodb.org/mongo-driver/v2/bson"
)

type (
	Type   string
	Status string
)

const (
	// --------------------------------------------------
	// Task statuses:
	// --------------------------------------------------

	// This means the task is ready for work once a worker thread gets to it.
	Added Status = "added"

	// This means a worker thread is actively processing the task.
	Processing Status = "processing"

	// This means no mismatches were found. (Yay!)
	Completed Status = "completed"

	// This can mean a few different things. Generally it means that at least
	// one mismatch was found. (It does *not* mean that the verifier failed to
	// complete the verification task.)
	Failed Status = "failed"

	// This is used for collection verification. It means the task successfully
	// created the data tasks, but there were mismatches in the
	// metadata/indexes.
	MetadataMismatch Status = "mismatch"

	// --------------------------------------------------
	// Task types:
	//
	// NB: Workers claim the types in PriorityTypes first, in that order.
	// They claim any other non-primary type only when no priority task is
	// available. See PriorityTypes for details.
	// --------------------------------------------------

	// A partitionIDRange task samples a range of _id values and inserts
	// verify-documents tasks for that range.
	PartitionIDRange Type = "partitionIDRange"

	// A partitionObjectIDs task is like a partitionIDRange task, but its
	// range comprises only ObjectIDs. These exist only in generation 0.
	// After creating some partitions, such a task may split the rest of its
	// range into two child tasks. That way the partitioning proceeds in
	// parallel.
	PartitionObjectIDs Type = "partitionObjectIDs"

	// A processRecheckQueue task converts enqueued rechecks into new
	// document-recheck tasks.
	ProcessRecheckQueue Type = "processRecheckQueue"

	// A verifyCollection task verifies collection metadata. In generation 0
	// it also inserts verifyDocuments tasks or partitioning (i.e.,
	// partitionIDRange & partitionObjectIDs) tasks.
	VerifyCollection Type = "verifyCollection"

	// The “workhorse” task type: verify a partition of documents.
	VerifyDocuments Type = "verifyDocuments"

	// The primary task creates a verifyCollection task for each
	// namespace.
	Primary Type = "primary"
)

// PriorityTypes are the task types that workers claim before any others.
// Workers claim them in this order:
//   - Recheck queue processing creates the generation’s document tasks,
//     so it should start ASAP.
//   - Collection-metadata tasks should run before document tasks.
//   - Document comparison is the bulk of the verifier’s work.
//
// Workers claim other (non-primary) types, e.g., partitioning, only when
// none of these is available.
//
// NB: The worker’s query sorts on type, so this must be in lexicographical
// order.
var PriorityTypes = mslices.Of(
	ProcessRecheckQueue,
	VerifyCollection,
	VerifyDocuments,
)

// Task stores source cluster info
type Task struct {
	PrimaryKey bson.ObjectID `bson:"_id"`
	Type       Type          `bson:"type"`
	Status     Status        `bson:"status"`
	Generation int           `bson:"generation"`

	// For recheck tasks, this stores the document IDs to check.
	Ids []bson.RawValue `bson:"_ids"`

	QueryFilter QueryFilter `bson:"query_filter" json:"query_filter"`

	// DocumentsCount means different things for different task types:
	//
	// Collection tasks: the source collection’s estimated docs count
	// Document-check tasks: not meaningful/unused
	// Document-recheck tasks: the number of docs to recheck
	DocumentsCount types.DocumentCount `bson:"documents_count"`

	// FoundSourceDocumentsCount is the number of docs found on the source.
	// It is set only when the task finishes.
	FoundSourceDocumentsCount types.DocumentCount `bson:"found_source_documents_count"`

	// SourceBytesCount means different things for different task types:
	//
	// Collection tasks: the source collection’s estimated size
	// Document tasks: the found source documents’ total bytes (set only after
	//     the task finishes)
	SourceBytesCount types.ByteCount `bson:"source_bytes_count"`

	// FirstMismatchTime correlates an index in Ids with the time when
	// this document was first seen to mismatch.
	FirstMismatchTime map[int32]bson.DateTime

	// SrcTimestamp records the optime of the latest source change event that
	// caused this (recheck) task to exist.
	SrcTimestamp option.Option[bson.Timestamp]

	// DstTimestamp is like SrcChangeOpTime but for the destination.
	DstTimestamp option.Option[bson.Timestamp]

	// ParentTaskID is the ID of the partitioning task that created this
	// task, if any. That is either:
	//   - the partitionIDRange or partitionObjectIDs task that created
	//     this verify-documents task, or
	//   - the partitionObjectIDs task that split its range to create this
	//     partitionObjectIDs task.
	ParentTaskID option.Option[bson.ObjectID] `bson:"parent_task_id,omitempty"`

	// OIDSplit records a partitionObjectIDs task’s decision to split before
	// the task creates its child tasks. That way a restart can finish the
	// split rather than redo (or duplicate) the task’s partitioning.
	OIDSplit option.Option[OIDSplit] `bson:"oid_split,omitempty"`
}

// OIDSplit describes how a partitionObjectIDs task divided the rest of its
// range: one child covers [From, Mid], the other [Mid, the task’s upper
// bound]. (Partition bounds are inclusive.)
type OIDSplit struct {
	From bson.ObjectID `bson:"from"`
	Mid  bson.ObjectID `bson:"mid"`
}

func (t *Task) AugmentLogWithDetails(evt *zerolog.Event) {
	if len(t.Ids) > 0 {
		evt.Int("documentCount", len(t.Ids))
	} else {
		evt.
			Stringer("min", t.QueryFilter.Partition.Key.Lower).
			Stringer("max", t.QueryFilter.Partition.Upper)
	}
}

func (t *Task) IsRecheck() bool {
	return t.Generation > 0
}
