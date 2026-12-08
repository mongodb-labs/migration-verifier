package partitions

import "github.com/mongodb-labs/migration-tools/mongotools"

// This package’s integration tests connect to the source directly, so they
// need the same driver compatibility as the verifier package.
func init() {
	mongotools.SetDriverCompatibility("4.0")
}
