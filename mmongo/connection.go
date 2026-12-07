package mmongo

import (
	"context"
	"net/url"

	"github.com/10gen/migration-verifier/buildvar"
	"github.com/10gen/migration-verifier/internal/logger"
	"github.com/mongodb-labs/migration-tools/mongotools"
	"github.com/pkg/errors"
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
	connstr, err := setDirectHostInConnectionString(
		baseConnstr,
		hostnameAndPort,
	)
	if err != nil {
		return nil, errors.Wrapf(err, "setting source connstr to connect directly to %#q", hostnameAndPort)
	}

	client, err := mongo.Connect(options.Client().
		ApplyURI(connstr).
		SetAppName(buildvar.GetClientAppName()),
	)
	if err != nil {
		return nil, errors.Wrapf(err, "connecting directly to source %#q", hostnameAndPort)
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

func setDirectHostInConnectionString(connstr, hostname string) (string, error) {
	parsedURI, err := url.ParseRequestURI(connstr)
	if err != nil {
		return "", errors.Wrapf(err, "parsing connection string")
	}

	parsedURI.Host = hostname

	_, connstr, err = mongotools.MaybeAddDirectConnection(parsedURI.String())
	if err != nil {
		return "", errors.Wrapf(err, "tweaking connection string to %#q to ensure direct connection", parsedURI.Host)
	}

	return connstr, nil
}
