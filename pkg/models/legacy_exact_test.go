package models

import "testing"

func TestIsStrictExactKindAndProtocol(t *testing.T) {
	strictKinds := []Kind{
		"", HTTP, HTTP2, GRPC_EXPORT,
		HTTPFault, HTTP2Fault, GRPCFault,
		MySQL, Postgres, PostgresV2, PostgresV3,
		Mongo, REDIS, KAFKA,
		Kind("SQS"), Kind("Pulsar"), Kind("ZooKeeper"), Aerospike, GENERIC,
		DNS, ConnectionFailure, RevokedTests, StreamEndKind,
	}
	for _, k := range strictKinds {
		if !IsStrictExactKind(k) {
			t.Errorf("IsStrictExactKind(%q) = false, want true", k)
		}
	}

	bypassKinds := []Kind{
		Kind("Couchbase"),
		Kind("Memcached"),
		Kind("HBase"),
		Kind("CustomUnknownProto"),
	}
	for _, k := range bypassKinds {
		if IsStrictExactKind(k) {
			t.Errorf("IsStrictExactKind(%q) = true, want false", k)
		}
	}

	strictProtos := []string{
		"", "HTTP", "Http", "HTTP/2", "http2", "gRPC", "grpc_export",
		"HttpFault", "Http2Fault", "GrpcFault",
		"MySQL", "Postgres", "PostgresV2", "PostgresV3", "PostgreSQL",
		"Mongo", "MongoDB", "Redis", "Kafka", "SQS", "Pulsar",
		"ZooKeeper", "Aerospike", "Generic",
		"DNS", "ConnectionFailure", "keploy-revoked-tests", "KeployStreamEnd",
	}
	for _, p := range strictProtos {
		if !IsStrictExactProtocol(p) {
			t.Errorf("IsStrictExactProtocol(%q) = false, want true", p)
		}
	}

	bypassProtos := []string{"Couchbase", "couchbase", "Memcached", "HBase", "CustomUnknownProto"}
	for _, p := range bypassProtos {
		if IsStrictExactProtocol(p) {
			t.Errorf("IsStrictExactProtocol(%q) = true, want false", p)
		}
	}
}
