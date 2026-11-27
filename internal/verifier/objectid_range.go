package verifier

import (
	"math/big"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// minObjectID and maxObjectID are the least and greatest possible ObjectID
// values. Between them they bound every ObjectID that either cluster could
// hold. That matters because partitions must also cover destination-only
// documents whose _id lies outside the source’s range of ObjectIDs.
var (
	minObjectID = bson.ObjectID{}
	maxObjectID = bson.ObjectID{
		0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
		0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
	}
)

// objectIDToBig interprets an ObjectID as a 96-bit big-endian unsigned
// integer. This preserves the server’s ordering of ObjectIDs, which compares
// them bytewise.
func objectIDToBig(oid bson.ObjectID) *big.Int {
	return new(big.Int).SetBytes(oid[:])
}

// bigToObjectID is objectIDToBig’s inverse. It panics if the value doesn’t
// fit in 96 bits, which would indicate a bug in the caller’s arithmetic.
func bigToObjectID(n *big.Int) bson.ObjectID {
	if n.Sign() < 0 || n.BitLen() > 8*len(bson.ObjectID{}) {
		panic("value out of ObjectID range: " + n.String())
	}

	var oid bson.ObjectID
	n.FillBytes(oid[:])

	return oid
}

// objectIDDistance returns hi − lo as an integer. It is negative if
// hi < lo.
func objectIDDistance(lo, hi bson.ObjectID) *big.Int {
	return new(big.Int).Sub(objectIDToBig(hi), objectIDToBig(lo))
}

// objectIDMidpoint returns the ObjectID halfway between lo and hi (rounded
// down). lo must not exceed hi.
func objectIDMidpoint(lo, hi bson.ObjectID) bson.ObjectID {
	dist := objectIDDistance(lo, hi)
	if dist.Sign() < 0 {
		panic("objectIDMidpoint: lo exceeds hi")
	}

	dist.Rsh(dist, 1)

	return bigToObjectID(dist.Add(dist, objectIDToBig(lo)))
}
