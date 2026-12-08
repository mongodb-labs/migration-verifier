package mmongo

import (
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/mongodb-labs/migration-tools/bsontools"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/connstring"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/topology"
)

func TestGetDirectClient(t *testing.T) {
	ctx := t.Context()

	client := getClientFromEnvOrSkip(t)

	status := struct {
		Members []struct {
			Name string
		}
	}{}

	raw, err := client.Database("admin").RunCommand(
		ctx,
		bson.D{{"replSetGetStatus", 1}},
	).Raw()
	if err != nil {
		t.Skipf("failed to fetch replset status: %v", err)
	}

	require.NoError(t, bson.Unmarshal(raw, &status))

	baseConnStr := getConnStrFromEnv().MustGetf("need connstr from env")

	for _, member := range status.Members {
		client, err := GetDirectClient(baseConnStr, member.Name)
		require.NoError(t, err, "connect to %#q", member.Name)

		resp, err := client.Database("admin").
			RunCommand(ctx, bson.D{{"isMaster", 1}}).
			Raw()
		require.NoError(t, err, "send isMaster")

		me, err := bsontools.RawLookup[string](resp, "me")
		require.NoError(t, err, "need “me”")

		assert.Equal(t, member.Name, me)
	}
}

// sentinelPassword appears in test connection strings only as a password.
// If an error message contains it, that message leaks credentials.
const sentinelPassword = "sentinel-pw-7c41e9"

func assertNoPasswordInError(t *testing.T, err error) {
	t.Helper()

	require.Error(t, err)

	assert.NotContains(t, err.Error(), sentinelPassword, "error message")
	assert.NotContains(t, fmt.Sprintf("%+v", err), sentinelPassword, "error message (%%+v)")
}

// TestGetDirectClient_Errors checks errors that GetDirectClient reports
// before it contacts any server. None of these needs a cluster.
func TestGetDirectClient_Errors(t *testing.T) {
	userinfo := "someuser:" + sentinelPassword

	cases := []struct {
		name    string
		connStr string
		check   func(*testing.T, error)
	}{
		{
			name:    "unparsable connection string",
			connStr: "mongodb://" + userinfo + "@h1:27017/%zz",
		},
		{
			name:    "bad escape in password",
			connStr: "mongodb://" + userinfo + "%zz@h1:27017/",
		},
		{
			name:    "invalid options",
			connStr: "mongodb://" + userinfo + "@h1:27017/?w=0&journal=true",
		},
		{
			name:    "SRV",
			connStr: "mongodb+srv://" + userinfo + "@cluster0.example.net/?authSource=admin",
			check: func(t *testing.T, err error) {
				assert.ErrorIs(t, err, connstring.ErrInvalidConnString)
			},
		},
		{
			name:    "loadBalanced",
			connStr: "mongodb://" + userinfo + "@h1:27017/?loadBalanced=true",
			check: func(t *testing.T, err error) {
				assert.ErrorIs(t, err, connstring.ErrLoadBalancedWithDirectConnection)
			},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			client, err := GetDirectClient(c.connStr, "h2:27017")
			if client != nil {
				_ = client.Disconnect(t.Context())
			}

			require.Error(t, err)
			assert.Nil(t, client)

			assertNoPasswordInError(t, err)

			if c.check != nil {
				c.check(t, err)
			}
		})
	}
}

// TestGetDirectClient_ReplicaSetMembers checks that GetDirectClient sends
// operations only to the requested member, however the source connection
// string describes the replica set. It needs a replica set with at least one
// secondary: a client that isn’t actually direct still reaches the primary,
// so only secondaries can reveal that.
func TestGetDirectClient_ReplicaSetMembers(t *testing.T) {
	ctx := t.Context()

	baseConnStr, setName, members := getSrcReplSetOrSkip(t)

	noPathConnStr := lo.Must(url.Parse(setURIOptions(
		t,
		baseConnStr,
		map[string]string{"replicaSet": setName},
	)))
	noPathConnStr.Path = ""

	variants := map[string]string{
		"replicaSet": setURIOptions(
			t,
			baseConnStr,
			map[string]string{"replicaSet": setName},
		),
		"lowercase replicaset, directConnection=false": setURIOptions(
			t,
			baseConnStr,
			map[string]string{
				"replicaset":       setName,
				"directConnection": "false",
			},
		),
		"no replicaSet":        setURIOptions(t, baseConnStr, nil),
		"no path before query": noPathConnStr.String(),
	}

	for variantName, connStr := range variants {
		for _, member := range members {
			t.Run(variantName+"/"+member, func(t *testing.T) {
				client, err := GetDirectClient(connStr, member)
				require.NoError(t, err)
				defer func() {
					assert.NoError(t, client.Disconnect(ctx))
				}()

				resp, err := client.Database("admin").
					RunCommand(ctx, bson.D{{"isMaster", 1}}).
					Raw()
				require.NoError(t, err, "send isMaster")

				me, err := bsontools.RawLookup[string](resp, "me")
				require.NoError(t, err, "need “me”")

				assert.Equal(t, member, me, "member that answered")

				// Reads must work even when the member is a secondary.
				err = client.Database("local").
					Collection("oplog.rs").
					FindOne(ctx, bson.D{}).
					Err()
				assert.NoError(t, err, "read from %#q", member)
			})
		}
	}
}

// TestGetDirectClient_WrongReplicaSetName checks that a direct client won’t
// use a member of a different replica set from the one the connection string
// names.
func TestGetDirectClient_WrongReplicaSetName(t *testing.T) {
	ctx := t.Context()

	baseConnStr, setName, members := getSrcReplSetOrSkip(t)

	connStr := setURIOptions(
		t,
		baseConnStr,
		map[string]string{
			"replicaSet":               "not-" + setName,
			"serverSelectionTimeoutMS": "1000",
		},
	)

	client, err := GetDirectClient(connStr, members[0])
	require.NoError(t, err)
	defer func() {
		assert.NoError(t, client.Disconnect(ctx))
	}()

	err = client.Database("admin").RunCommand(ctx, bson.D{{"hello", 1}}).Err()

	var selErr topology.ServerSelectionError
	assert.ErrorAs(t, err, &selErr)
}

// TestGetDirectClient_AuthFailureHidesPassword checks that a failed
// authentication doesn’t put the password in the error message.
func TestGetDirectClient_AuthFailureHidesPassword(t *testing.T) {
	ctx := t.Context()

	baseConnStr, _, members := getSrcReplSetOrSkip(t)

	parsed := lo.Must(url.Parse(baseConnStr))
	parsed.User = url.UserPassword("migration-verifier-no-such-user", sentinelPassword)

	client, err := GetDirectClient(parsed.String(), members[len(members)-1])
	require.NoError(t, err)
	defer func() {
		assert.NoError(t, client.Disconnect(ctx))
	}()

	err = client.Database("local").
		Collection("oplog.rs").
		FindOne(ctx, bson.D{}).
		Err()

	assertNoPasswordInError(t, err)
}

// getSrcReplSetOrSkip returns the MVTEST_SRC connection string, its replica
// set’s name, and its members’ host/port strings. It skips the test unless
// MVTEST_SRC is a replica set with at least 2 members.
func getSrcReplSetOrSkip(t *testing.T) (string, string, []string) {
	t.Helper()

	connStr := os.Getenv("MVTEST_SRC")
	if connStr == "" {
		t.Skip("No MVTEST_SRC found; skipping.")
	}

	client, err := mongo.Connect(options.Client().ApplyURI(connStr))
	require.NoError(t, err)
	defer func() {
		assert.NoError(t, client.Disconnect(t.Context()))
	}()

	status := struct {
		Set     string
		Members []struct {
			Name string
		}
	}{}

	err = client.Database("admin").
		RunCommand(t.Context(), bson.D{{"replSetGetStatus", 1}}).
		Decode(&status)
	if err != nil {
		t.Skipf("MVTEST_SRC isn’t a replica set (%v); skipping.", err)
	}

	if len(status.Members) < 2 {
		t.Skipf("MVTEST_SRC has %d member(s), but this test needs a secondary; skipping.", len(status.Members))
	}

	return connStr,
		status.Set,
		lo.Map(
			status.Members,
			func(m struct{ Name string }, _ int) string { return m.Name },
		)
}

// setURIOptions returns the given connection string with its replicaSet &
// directConnection options removed, whatever their case, and then the given
// options set.
func setURIOptions(t *testing.T, connStr string, opts map[string]string) string {
	t.Helper()

	parsed, err := url.Parse(connStr)
	require.NoError(t, err)

	query := parsed.Query()
	for key := range query {
		if strings.EqualFold(key, "replicaSet") || strings.EqualFold(key, "directConnection") {
			query.Del(key)
		}
	}

	for key, val := range opts {
		query.Set(key, val)
	}

	parsed.RawQuery = query.Encode()

	return parsed.String()
}
