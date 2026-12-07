package mongotools

import (
	"math/big"

	"github.com/samber/lo"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// ObjectIDMidpoint returns the ObjectID halfway between a and b (rounded down).
// a & b can be in either order.
func ObjectIDMidpoint(a, b bson.ObjectID) bson.ObjectID {
	dist := objectIDDistance(a, b)

	if dist.Sign() < 0 {
		a = b

		dist.Abs(dist)
	}

	dist.Rsh(dist, 1)

	return bigToObjectID(dist.Add(dist, objectIDToBig(a)))
}

// objectIDToBig interprets an ObjectID as a 96-bit big-endian unsigned
// integer. This preserves the server’s ordering of ObjectIDs, which compares
// them bytewise.
func objectIDToBig(oid bson.ObjectID) *big.Int {
	return new(big.Int).SetBytes(oid[:])
}

// bigToObjectID is objectIDToBig’s inverse. It panics if the value doesn’t
// fit in 96 bits, which would indicate a bug in the caller’s arithmetic.
func bigToObjectID(n *big.Int) bson.ObjectID {
	lo.Assertf(
		n.Sign() >= 0 && n.BitLen() <= 8*len(bson.ObjectID{}),
		"value (%v) must fit in the ObjectID range",
		n,
	)

	var oid bson.ObjectID
	n.FillBytes(oid[:])

	return oid
}

// objectIDDistance returns hi − lo as an integer. It is negative if
// hi < lo.
func objectIDDistance(low, high bson.ObjectID) *big.Int {
	return new(big.Int).Sub(objectIDToBig(high), objectIDToBig(low))
}
