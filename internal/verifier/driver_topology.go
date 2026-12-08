package verifier

import "github.com/mongodb-labs/migration-tools/mongotools"

func init() {
	mongotools.SetDriverCompatibility("4.0")
}
