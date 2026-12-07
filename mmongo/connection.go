package mmongo

import (
	"context"
	"errors"
	"fmt"
	"net/url"

	"github.com/10gen/migration-verifier/buildvar"
	"github.com/10gen/migration-verifier/internal/logger"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// GetDirectClient creates a direct connection by parsing a connection
// string as a URI and replacing its authority section. This preserves any
// options in the connection string, including authentication.
//
// This is useful if, e.g., you need to pin requests to a particular node
// in a replica set.
//
// The caller MUST Disconnect() the returned client (cf. DisconnectOrWarn).
// Otherwise the client’s monitors & pooled connections persist indefinitely.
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

// DisconnectOrWarn disconnects the given client and logs a warning on
// failure. This is meant for clients whose closure shouldn’t affect the
// outcome of the work that used them (e.g., those from GetDirectClient).
//
// If ctx is canceled, the driver closes the client’s connections forcibly.
func DisconnectOrWarn(
	ctx context.Context,
	l *logger.Logger,
	client *mongo.Client,
) {
	if err := client.Disconnect(ctx); err != nil {
		l.Warn().
			Err(err).
			Msg("Failed to disconnect MongoDB client.")
	}
}
