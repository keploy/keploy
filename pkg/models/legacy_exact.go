package models

import "strings"

// IsStrictExactKind reports whether kind belongs to one of the 12 strict
// protocol parsers, a keploy control/infra kind, or a kind with explicit
// strict store hooks registered. Any other kind (such as Couchbase,
// Memcached, HBase, or an unknown custom kind) keeps v3.13.23 store semantics
// in default mode (when KEPLOY_PROVEN is unset).
func IsStrictExactKind(kind Kind) bool {
	switch kind {
	case "", HTTP, HTTP2, GRPC_EXPORT,
		HTTPFault, HTTP2Fault, GRPCFault,
		MySQL, Postgres, PostgresV2, PostgresV3,
		Mongo, REDIS, KAFKA,
		Kind("SQS"), Kind("Pulsar"), Kind("ZooKeeper"), Aerospike, GENERIC,
		DNS, ConnectionFailure, RevokedTests, StreamEndKind:
		return true
	}
	if _, ok := ConcurrentKeysOf(kind); ok || CarryOverKind(kind) {
		return true
	}
	return false
}

// IsStrictExactProtocol reports whether a protocol label (such as a Mock.Kind
// string or UnmatchedCall.Protocol) belongs to one of the 12 strict protocol
// parsers or a keploy control/infra kind. Empty labels return true so synthetic
// calls without protocol metadata are not bypassed.
func IsStrictExactProtocol(proto string) bool {
	p := strings.ToLower(strings.TrimSpace(proto))
	if p == "" {
		return true
	}
	switch p {
	case "http", "http2", "http/2", "grpc", "grpc_export",
		"httpfault", "http2fault", "grpcfault",
		"mysql", "postgres", "postgresv2", "postgresv3", "postgresql",
		"mongo", "mongodb", "redis", "kafka", "sqs", "pulsar",
		"zookeeper", "aerospike", "generic",
		"dns", "connectionfailure", "keploy-revoked-tests", "keploystreamend":
		return true
	default:
		return false
	}
}
