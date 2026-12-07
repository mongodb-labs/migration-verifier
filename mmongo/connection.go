package mmongo

import (
	"errors"
	"fmt"
	"net/url"

	"github.com/10gen/migration-verifier/buildvar"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// GetDirectClient creates a direct connection by parsing a connection
// string as a URI and replacing its authority section. This preserves any
// options in the connection string, including authentication.
//
// This is useful if, e.g., you need to pin requests to a particular node
// in a replica set.
func GetDirectClient(
	baseConnstr string,
	hostnameAndPort string,
) (*mongo.Client, error) {
	parsed, err := url.ParseRequestURI(baseConnstr)
	if err != nil {
		if urlErr, ok := errors.AsType[*url.Error](err); ok {
			return nil, fmt.Errorf("parsing connection string: %w", urlErr.Err)
		}

		return nil, fmt.Errorf("parsing connection string: %w", err)
	}

	if parsed.Scheme != "mongodb" {
		return nil, fmt.Errorf("unsupported scheme %q in connection string", parsed.Scheme)
	}

	parsed.Host = hostnameAndPort

	if parsed.Path == "" {
		parsed.Path = "/"
	}

	client, err := mongo.Connect(options.Client().
		ApplyURI(parsed.String()).
		SetDirect(true).
		SetAppName(buildvar.GetClientAppName()),
	)
	if err != nil {
		return nil, fmt.Errorf("connecting directly to source %#q: %w", hostnameAndPort, err)
	}

	return client, err
}
