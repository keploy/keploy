package provenswitch

import (
	"strings"
	"sync"
)

// Canonical protocol keys for ExactMatchingFor. Every protocol parser and
// shared store/replay gate resolves its protocol through CanonicalProtocol
// and reads the single constant table exactMatchingByProtocol below.
const (
	ProtocolHTTP      = "http"
	ProtocolGeneric   = "generic"
	ProtocolZooKeeper = "zookeeper"
	ProtocolAerospike = "aerospike"

	ProtocolMySQL    = "mysql"
	ProtocolPostgres = "postgres"
	ProtocolMongo    = "mongo"
	ProtocolRedis    = "redis"
	ProtocolGRPC     = "grpc" // covers gRPC + HTTP/2
	ProtocolKafka    = "kafka"
	ProtocolSQS      = "sqs"
	ProtocolPulsar   = "pulsar"
)

// exactMatchingByProtocol is the single constant table controlling which
// protocols run strict exact matching. A protocol whose entry is false (or
// absent) runs v3.13.23 behaviour across its parser, store/proxy boundary,
// eligibility (49b), verdicts, and report notices.
//
// This table is constant code only: no environment variable, flag, config
// field, or user-facing message overrides it. A protocol's own merge commit
// flips only its own line to true.
var exactMatchingByProtocol = map[string]bool{
	ProtocolHTTP:      true,
	ProtocolGeneric:   true,
	ProtocolZooKeeper: true,
	ProtocolAerospike: true,

	ProtocolMySQL:    false,
	ProtocolPostgres: false,
	ProtocolMongo:    false,
	ProtocolRedis:    false,
	ProtocolGRPC:     false,
	ProtocolKafka:    false,
	ProtocolSQS:      false,
	ProtocolPulsar:   false,
}

// CanonicalProtocol normalizes a protocol name, models.Kind, or
// integrations.IntegrationType string into its canonical key in
// exactMatchingByProtocol. Unlisted or empty values return "".
func CanonicalProtocol(name string) string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "http", "httpfault":
		return ProtocolHTTP
	case "generic":
		return ProtocolGeneric
	case "zookeeper", "zk":
		return ProtocolZooKeeper
	case "aerospike":
		return ProtocolAerospike
	case "mysql":
		return ProtocolMySQL
	case "postgres", "postgresv1", "postgres_v1", "postgresv2", "postgres_v2", "postgresv3", "postgres_v3", "postgresql":
		return ProtocolPostgres
	case "mongo", "mongodb", "mongo_v1", "mongo_v2", "mongov1", "mongov2":
		return ProtocolMongo
	case "redis":
		return ProtocolRedis
	case "grpc", "grpc_export", "grpcfault", "http2", "http2fault", "http/2", "h2":
		return ProtocolGRPC
	case "kafka":
		return ProtocolKafka
	case "sqs", "awssqs", "aws_sqs":
		return ProtocolSQS
	case "pulsar":
		return ProtocolPulsar
	default:
		return ""
	}
}

// ExactMatchingFor reports whether strict exact matching is enabled for
// protocol: ExactMatching() AND the protocol's line in exactMatchingByProtocol.
// Unknown or unlisted protocols return false.
func ExactMatchingFor(protocol string) bool {
	if !ExactMatching() {
		return false
	}
	return exactMatchingByProtocol[CanonicalProtocol(protocol)]
}

var unknownProtocolsLogged sync.Map

// NoteUnknownProtocol reports whether kind is a non-empty, unlisted protocol
// name that has not been noted yet in this process, so callers can emit a
// single debug log per unknown kind. Known protocols (including empty or
// non-protocol kinds like DNS/ConnectionFailure) return false.
func NoteUnknownProtocol(kind string) bool {
	norm := strings.ToLower(strings.TrimSpace(kind))
	if norm == "" || norm == "dns" || norm == "connectionfailure" || norm == "revokedtests" {
		return false
	}
	if CanonicalProtocol(norm) != "" {
		return false
	}
	_, already := unknownProtocolsLogged.LoadOrStore(norm, struct{}{})
	return !already
}
