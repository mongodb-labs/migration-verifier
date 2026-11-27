package verifier

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestObjectIDMidpoint(t *testing.T) {
	mustOID := func(hex string) bson.ObjectID {
		oid, err := bson.ObjectIDFromHex(hex)
		require.NoError(t, err)

		return oid
	}

	low := mustOID("000000000000000000000000")
	high := mustOID("000000000000000000000010")

	assert.Equal(t, "000000000000000000000008", objectIDMidpoint(low, high).Hex())
	assert.Equal(t, low, objectIDMidpoint(low, low))

	// The midpoint carries across bytes, which a bytewise average wouldn’t.
	assert.Equal(
		t,
		"000000000000000000000180",
		objectIDMidpoint(mustOID("0000000000000000000000ff"), mustOID("000000000000000000000201")).Hex(),
	)

	assert.Equal(t, "7fffffffffffffffffffffff", objectIDMidpoint(minObjectID, maxObjectID).Hex())

	assert.Equal(t, 1, objectIDDistance(low, high).Sign())
	assert.Equal(t, -1, objectIDDistance(high, low).Sign())

	assert.Panics(t, func() { objectIDMidpoint(high, low) }, "lower bound must not exceed upper")
}
