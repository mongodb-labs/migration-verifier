package verifier

import (
	"bytes"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// minObjectID and maxObjectID are the least and greatest possible ObjectID
// values. Between them they bound every ObjectID that either cluster could
// hold.
var (
	minObjectID = bson.ObjectID{}
	maxObjectID = bson.ObjectID(bytes.Repeat([]byte{0xff}, len(bson.ObjectID{})))
)
