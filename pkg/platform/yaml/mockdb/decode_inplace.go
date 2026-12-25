package mockdb

import (
	"bytes"
	"encoding/base64"
	"errors"
	"maps"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
	"go.keploy.io/server/v3/pkg/models/postgres"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/pkg/platform/yaml/internal/yamlstream"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/wiremessage"
	"go.uber.org/zap"
	yamlLib "gopkg.in/yaml.v3"
)

// decode_inplace.go decodes a raw YAML mock document directly into *models.Mock
// in a single pull-event pass over yamlstream.Parser, bypassing yaml.Node tree
// construction (and the second/third Node.Decode passes for specs and MySQL/
// Mongo/PostgresV2 wire messages).
//
// Any document using a feature better served by gopkg.in/yaml.v3 -- custom
// MockYAMLMapper kinds, ConnectionFailure, PostgresV3, YAML anchors/aliases
// or merge keys (<<:), spec before kind, MySQL/Mongo message before header,
// duplicate keys, or syntax/type errors -- returns handled=false so the
// caller falls back cleanly to yamlLib.Unmarshal + decodeMocks with identical
// semantics and error text.

// errFallback signals decodeYAMLDocInPlace to fall back to yamlLib.Unmarshal.
var errFallback = errors.New("fallback to yaml.v3")

var yamlStreamParserPool = sync.Pool{
	New: func() any { return yamlstream.NewParserBytes(nil) },
}

const maxInPlaceNesting = 64

var (
	yamlLongTagPrefixBytes = []byte("tag:yaml.org,2002:")
	tagNull                = []byte("!!null")
	tagStr                 = []byte("!!str")
	tagInt                 = []byte("!!int")
	tagFloat               = []byte("!!float")
	tagBool                = []byte("!!bool")
	tagTimestamp           = []byte("!!timestamp")
	tagBinary              = []byte("!!binary")
	tagMap                 = []byte("!!map")
	tagSeq                 = []byte("!!seq")
	tagMerge               = []byte("!!merge")
	keyMerge               = []byte("<<")
)

// decodeYAMLDocInPlace attempts to decode one raw YAML mock document in a
// single pass without building a yaml.Node tree. When handled is false (with
// err == nil), the caller falls back to yamlLib.Unmarshal + decodeMocks.
func decodeYAMLDocInPlace(raw []byte, logger *zap.Logger, rewrite bool) ([]*models.Mock, string, models.Kind, bool, error) {
	if len(raw) == 0 {
		return nil, "", "", false, nil
	}
	sp := yamlStreamParserPool.Get().(*yamlstream.Parser)
	sp.ResetBytes(raw)
	defer func() {
		sp.ReleaseInput()
		yamlStreamParserPool.Put(sp)
	}()

	d := inPlaceDecoder{sp: sp}
	mocks, name, kind, err := d.decodeDocument(logger, rewrite)
	if err != nil {
		if errors.Is(err, errFallback) {
			return nil, "", "", false, nil
		}
		return nil, "", "", true, err
	}
	return mocks, name, kind, true, nil
}

// decodeYAMLDocToNetworkTrafficDoc parses a raw YAML mock document into a
// yaml.NetworkTrafficDoc using the pooled yamlstream pull parser (bypassing
// gopkg.in/yaml.v3's 512-byte scanner) for kinds declined by
// decodeYAMLDocInPlace (such as PostgresV3 or registered external mappers).
// Any unsupported YAML feature (anchors, aliases, merge keys, duplicate keys,
// non-string top-level keys, or syntax errors) returns (nil, false) so the
// caller falls back verbatim to yamlLib.Unmarshal.
func decodeYAMLDocToNetworkTrafficDoc(raw []byte) (*yaml.NetworkTrafficDoc, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	sp := yamlStreamParserPool.Get().(*yamlstream.Parser)
	sp.ResetBytes(raw)
	defer func() {
		sp.ReleaseInput()
		yamlStreamParserPool.Put(sp)
	}()

	d := inPlaceDecoder{sp: sp}
	doc, err := d.decodeNetworkTrafficDoc()
	if err != nil {
		return nil, false
	}
	return doc, true
}

func (d *inPlaceDecoder) decodeNetworkTrafficDoc() (*yaml.NetworkTrafficDoc, error) {
	if err := d.next(); err != nil || d.ev.Type != yamlstream.StreamStartEvent {
		return nil, errFallback
	}
	if err := d.next(); err != nil || d.ev.Type != yamlstream.DocumentStartEvent {
		return nil, errFallback
	}
	if err := d.next(); err != nil || d.ev.Type != yamlstream.MappingStartEvent {
		return nil, errFallback
	}

	var (
		doc          yaml.NetworkTrafficDoc
		seen         uint64
		extraUnknown map[string]struct{}
	)
	const (
		bitVersion = iota
		bitKind
		bitName
		bitSpec
		bitAsync
		bitNoise
		bitLastUpdated
		bitCurl
		bitConnectionID
		bitStart
		bitVariables
		bitClocks
		bitAuthored
		bitReal
		bitOrigin
	)

	for {
		key, done, err := d.nextKey()
		if err != nil {
			return nil, err
		}
		if done {
			break
		}
		switch string(key) {
		case "version":
			if seen&(1<<bitVersion) != 0 {
				return nil, errFallback
			}
			seen |= 1 << bitVersion
			s, err := d.decodeString()
			if err != nil {
				return nil, err
			}
			doc.Version = models.Version(s)
		case "kind":
			if seen&(1<<bitKind) != 0 {
				return nil, errFallback
			}
			seen |= 1 << bitKind
			s, err := d.decodeString()
			if err != nil {
				return nil, err
			}
			doc.Kind = models.Kind(s)
		case "name":
			if seen&(1<<bitName) != 0 {
				return nil, errFallback
			}
			seen |= 1 << bitName
			s, err := d.decodeString()
			if err != nil {
				return nil, err
			}
			doc.Name = s
		case "spec":
			if seen&(1<<bitSpec) != 0 {
				return nil, errFallback
			}
			seen |= 1 << bitSpec
			n, err := d.buildSubNode(0)
			if err != nil {
				return nil, err
			}
			doc.Spec = *n
		case "async":
			if seen&(1<<bitAsync) != 0 {
				return nil, errFallback
			}
			seen |= 1 << bitAsync
			a, err := d.decodeAsyncMeta()
			if err != nil {
				return nil, err
			}
			doc.Async = a
		case "noise":
			if seen&(1<<bitNoise) != 0 {
				return nil, errFallback
			}
			seen |= 1 << bitNoise
			n, err := d.decodeDocNoise()
			if err != nil {
				return nil, err
			}
			doc.Noise = n
		case "last_updated":
			if seen&(1<<bitLastUpdated) != 0 {
				return nil, errFallback
			}
			seen |= 1 << bitLastUpdated
			if err := d.decodeSubNode(&doc.LastUpdated); err != nil {
				return nil, err
			}
		case "curl":
			if seen&(1<<bitCurl) != 0 {
				return nil, errFallback
			}
			seen |= 1 << bitCurl
			s, err := d.decodeString()
			if err != nil {
				return nil, err
			}
			doc.Curl = s
		case "connectionId":
			if seen&(1<<bitConnectionID) != 0 {
				return nil, errFallback
			}
			seen |= 1 << bitConnectionID
			s, err := d.decodeString()
			if err != nil {
				return nil, err
			}
			doc.ConnectionID = s
		case "start":
			if seen&(1<<bitStart) != 0 {
				return nil, errFallback
			}
			seen |= 1 << bitStart
			s, err := d.decodeString()
			if err != nil {
				return nil, err
			}
			doc.Start = s
		case "variables":
			if seen&(1<<bitVariables) != 0 {
				return nil, errFallback
			}
			seen |= 1 << bitVariables
			if err := d.decodeSubNode(&doc.Variables); err != nil {
				return nil, err
			}
		case "clocks":
			if seen&(1<<bitClocks) != 0 {
				return nil, errFallback
			}
			seen |= 1 << bitClocks
			if err := d.decodeSubNode(&doc.Clocks); err != nil {
				return nil, err
			}
		case "authored":
			if seen&(1<<bitAuthored) != 0 {
				return nil, errFallback
			}
			seen |= 1 << bitAuthored
			if err := d.decodeSubNode(&doc.Authored); err != nil {
				return nil, err
			}
		case "real":
			if seen&(1<<bitReal) != 0 {
				return nil, errFallback
			}
			seen |= 1 << bitReal
			sl, err := d.decodeStringSlice()
			if err != nil {
				return nil, err
			}
			doc.Real = sl
		case "origin":
			if seen&(1<<bitOrigin) != 0 {
				return nil, errFallback
			}
			seen |= 1 << bitOrigin
			o, err := d.decodeOrigin()
			if err != nil {
				return nil, err
			}
			doc.Origin = o
		default:
			if err := d.skipUnknownKey(key, &extraUnknown); err != nil {
				return nil, err
			}
		}
	}

	if err := d.next(); err != nil || d.ev.Type != yamlstream.DocumentEndEvent {
		return nil, errFallback
	}
	if err := d.next(); err != nil || d.ev.Type != yamlstream.StreamEndEvent {
		return nil, errFallback
	}
	return &doc, nil
}

type inPlaceDecoder struct {
	sp *yamlstream.Parser
	ev yamlstream.RawEvent
}

func (d *inPlaceDecoder) next() error {
	if err := d.sp.NextEventRaw(&d.ev); err != nil {
		return errFallback
	}
	if len(d.ev.Anchor) > 0 || d.ev.Type == yamlstream.AliasEvent {
		return errFallback
	}
	if len(d.ev.Tag) > 0 {
		switch d.ev.Type {
		case yamlstream.MappingStartEvent:
			if !bytes.Equal(shortTagBytes(d.ev.Tag), tagMap) {
				return errFallback
			}
		case yamlstream.SequenceStartEvent:
			if !bytes.Equal(shortTagBytes(d.ev.Tag), tagSeq) {
				return errFallback
			}
		}
	}
	return nil
}

// nextKey pulls the next mapping key or detects MappingEndEvent. Non-scalar
// keys, merge keys (<<:), null keys, and non-string tagged keys fall back.
func (d *inPlaceDecoder) nextKey() ([]byte, bool, error) {
	if err := d.next(); err != nil {
		return nil, false, err
	}
	if d.ev.Type == yamlstream.MappingEndEvent {
		return nil, true, nil
	}
	if d.ev.Type != yamlstream.ScalarEvent {
		return nil, false, errFallback
	}
	tag := shortTagBytes(d.ev.Tag)
	if bytes.Equal(tag, tagMerge) || (len(tag) == 0 && d.ev.ScalarStyle == yamlstream.PlainScalarStyle && bytes.Equal(d.ev.Value, keyMerge)) {
		return nil, false, errFallback
	}
	if len(tag) > 0 && !bytes.Equal(tag, tagStr) {
		return nil, false, errFallback
	}
	if len(tag) == 0 && d.ev.ScalarStyle == yamlstream.PlainScalarStyle && isNullBytes(d.ev.Value) {
		return nil, false, errFallback
	}
	return d.ev.Value, false, nil
}

// skipValue consumes the next complete YAML value (scalar, sequence, or
// mapping), still rejecting anchors, aliases, and merge keys inside it.
func (d *inPlaceDecoder) skipValue() error {
	if err := d.next(); err != nil {
		return err
	}
	return d.skipCurrentValue()
}

func (d *inPlaceDecoder) skipCurrentValue() error {
	switch d.ev.Type {
	case yamlstream.ScalarEvent:
		return nil
	case yamlstream.MappingStartEvent, yamlstream.SequenceStartEvent:
		depth := 1
		for depth > 0 {
			if err := d.next(); err != nil {
				return err
			}
			switch d.ev.Type {
			case yamlstream.MappingStartEvent, yamlstream.SequenceStartEvent:
				depth++
				if depth > maxInPlaceNesting {
					return errFallback
				}
			case yamlstream.MappingEndEvent, yamlstream.SequenceEndEvent:
				depth--
			case yamlstream.ScalarEvent:
				tag := shortTagBytes(d.ev.Tag)
				if bytes.Equal(tag, tagMerge) || (len(tag) == 0 && d.ev.ScalarStyle == yamlstream.PlainScalarStyle && bytes.Equal(d.ev.Value, keyMerge)) {
					return errFallback
				}
			default:
				return errFallback
			}
		}
		return nil
	default:
		return errFallback
	}
}

func (d *inPlaceDecoder) skipUnknownKey(key []byte, extra *map[string]struct{}) error {
	if *extra == nil {
		*extra = make(map[string]struct{}, 2)
	}
	ks := string(key)
	if _, dup := (*extra)[ks]; dup {
		return errFallback
	}
	(*extra)[ks] = struct{}{}
	return d.skipValue()
}

// decodeEmptyOrNullSequence accepts null or an empty YAML sequence ([]),
// falling back on any non-empty sequence or other node type.
func (d *inPlaceDecoder) decodeEmptyOrNullSequence() error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type == yamlstream.SequenceStartEvent {
		if err := d.next(); err != nil {
			return err
		}
		if d.ev.Type == yamlstream.SequenceEndEvent {
			return nil
		}
	}
	return errFallback
}

// decodeEmptyOrNullMapping accepts null or an empty YAML mapping ({}),
// falling back on any non-empty mapping or other node type.
func (d *inPlaceDecoder) decodeEmptyOrNullMapping() error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type == yamlstream.MappingStartEvent {
		if err := d.next(); err != nil {
			return err
		}
		if d.ev.Type == yamlstream.MappingEndEvent {
			return nil
		}
	}
	return errFallback
}

// buildSubNode constructs a small yamlLib.Node for rare, small nested blocks
// (variables, clocks, authored, last_updated, fault) so they decode with
// exact yaml.v3 rules while keeping the rest of the document node-free.
func (d *inPlaceDecoder) buildSubNode(depth int) (*yamlLib.Node, error) {
	if err := d.next(); err != nil {
		return nil, err
	}
	return d.buildSubNodeFromCurrent(depth)
}

func (d *inPlaceDecoder) buildSubNodeFromCurrent(depth int) (*yamlLib.Node, error) {
	if depth > maxInPlaceNesting {
		return nil, errFallback
	}
	switch d.ev.Type {
	case yamlstream.ScalarEvent:
		var style yamlLib.Style
		switch d.ev.ScalarStyle {
		case yamlstream.DoubleQuotedScalarStyle:
			style = yamlLib.DoubleQuotedStyle
		case yamlstream.SingleQuotedScalarStyle:
			style = yamlLib.SingleQuotedStyle
		case yamlstream.LiteralScalarStyle:
			style = yamlLib.LiteralStyle
		case yamlstream.FoldedScalarStyle:
			style = yamlLib.FoldedStyle
		}
		val := string(d.ev.Value)
		tag := ""
		if st := shortTagBytes(d.ev.Tag); len(st) > 0 {
			if bytes.Equal(st, tagMerge) {
				return nil, errFallback
			}
			tag = string(st)
			style |= yamlLib.TaggedStyle
		} else if style != 0 {
			tag = "!!str"
		} else if bytes.Equal(d.ev.Value, keyMerge) {
			return nil, errFallback
		} else if isNullBytes(d.ev.Value) {
			tag = "!!null"
		}
		n := &yamlLib.Node{
			Kind:   yamlLib.ScalarNode,
			Style:  style,
			Tag:    tag,
			Value:  val,
			Line:   d.ev.Line,
			Column: d.ev.Column,
		}
		if n.Tag == "" {
			n.Tag = n.ShortTag()
		}
		return n, nil
	case yamlstream.SequenceStartEvent:
		n := &yamlLib.Node{
			Kind:   yamlLib.SequenceNode,
			Tag:    "!!seq",
			Line:   d.ev.Line,
			Column: d.ev.Column,
		}
		if st := shortTagBytes(d.ev.Tag); len(st) > 0 {
			n.Tag = string(st)
			n.Style |= yamlLib.TaggedStyle
		}
		if d.ev.FlowStyle {
			n.Style |= yamlLib.FlowStyle
		}
		for {
			if err := d.next(); err != nil {
				return nil, err
			}
			if d.ev.Type == yamlstream.SequenceEndEvent {
				return n, nil
			}
			child, err := d.buildSubNodeFromCurrent(depth + 1)
			if err != nil {
				return nil, err
			}
			n.Content = append(n.Content, child)
		}
	case yamlstream.MappingStartEvent:
		n := &yamlLib.Node{
			Kind:   yamlLib.MappingNode,
			Tag:    "!!map",
			Line:   d.ev.Line,
			Column: d.ev.Column,
		}
		if st := shortTagBytes(d.ev.Tag); len(st) > 0 {
			n.Tag = string(st)
			n.Style |= yamlLib.TaggedStyle
		}
		if d.ev.FlowStyle {
			n.Style |= yamlLib.FlowStyle
		}
		var seenKeys map[string]struct{}
		for {
			if err := d.next(); err != nil {
				return nil, err
			}
			if d.ev.Type == yamlstream.MappingEndEvent {
				return n, nil
			}
			kNode, err := d.buildSubNodeFromCurrent(depth + 1)
			if err != nil {
				return nil, err
			}
			if kNode.Kind == yamlLib.ScalarNode {
				if seenKeys == nil {
					seenKeys = make(map[string]struct{}, 4)
				}
				if _, dup := seenKeys[kNode.Value]; dup {
					return nil, errFallback
				}
				seenKeys[kNode.Value] = struct{}{}
			}
			vNode, err := d.buildSubNode(depth + 1)
			if err != nil {
				return nil, err
			}
			n.Content = append(n.Content, kNode, vNode)
		}
	default:
		return nil, errFallback
	}
}

func (d *inPlaceDecoder) decodeSubNode(dst any) error {
	n, err := d.buildSubNode(0)
	if err != nil {
		return err
	}
	if n.Kind == yamlLib.ScalarNode && n.Tag == "!!null" {
		if !isNullBytes([]byte(n.Value)) {
			return errFallback
		}
		return nil
	}
	if err := n.Decode(dst); err != nil {
		return errFallback
	}
	return nil
}

// -- Top-level document decode ------------------------------------------------

func (d *inPlaceDecoder) decodeDocument(logger *zap.Logger, rewrite bool) ([]*models.Mock, string, models.Kind, error) {
	if err := d.next(); err != nil || d.ev.Type != yamlstream.StreamStartEvent {
		return nil, "", "", errFallback
	}
	if err := d.next(); err != nil || d.ev.Type != yamlstream.DocumentStartEvent {
		return nil, "", "", errFallback
	}
	if err := d.next(); err != nil || d.ev.Type != yamlstream.MappingStartEvent {
		return nil, "", "", errFallback
	}

	var (
		version      models.Version
		docKind      models.Kind
		hasKind      bool
		hasSpec      bool
		name         string
		connectionID string
		start        string
		noise        *yaml.DocNoise
		async        *models.AsyncMeta
		variables    models.MockVariables
		clocks       map[string]models.ClockOffset
		authored     *models.Authored
		origin       *models.Origin

		// Per-kind decoded spec container (populated only for docKind).
		httpSpec     models.HTTPSchema
		http2Spec    models.HTTP2Schema
		grpcSpec     models.GrpcSpec
		dnsSpec      models.DNSSchema
		genericSpec  models.GenericSchema
		mysqlSpec    models.MockSpec
		mongoSpec    models.MockSpec
		pg2Spec      models.MockSpec
		seen         uint64
		extraUnknown map[string]struct{}
	)

	const (
		bitVersion = iota
		bitKind
		bitName
		bitSpec
		bitAsync
		bitNoise
		bitLastUpdated
		bitCurl
		bitConnectionID
		bitStart
		bitVariables
		bitClocks
		bitAuthored
		bitReal
		bitOrigin
	)

	for {
		key, done, err := d.nextKey()
		if err != nil {
			return nil, "", "", err
		}
		if done {
			break
		}
		switch string(key) {
		case "version":
			if seen&(1<<bitVersion) != 0 {
				return nil, "", "", errFallback
			}
			seen |= 1 << bitVersion
			s, err := d.decodeString()
			if err != nil {
				return nil, "", "", err
			}
			version = models.Version(s)
		case "kind":
			if seen&(1<<bitKind) != 0 {
				return nil, "", "", errFallback
			}
			seen |= 1 << bitKind
			s, err := d.decodeString()
			if err != nil {
				return nil, "", "", err
			}
			docKind = models.Kind(s)
			hasKind = true
			if !isInPlaceKind(docKind) {
				return nil, "", "", errFallback
			}
		case "name":
			if seen&(1<<bitName) != 0 {
				return nil, "", "", errFallback
			}
			seen |= 1 << bitName
			s, err := d.decodeString()
			if err != nil {
				return nil, "", "", err
			}
			name = s
		case "spec":
			if seen&(1<<bitSpec) != 0 || !hasKind {
				return nil, "", "", errFallback
			}
			seen |= 1 << bitSpec
			hasSpec = true
			switch docKind {
			case models.HTTP, models.HTTPFault:
				if err := d.decodeHTTPSpec(&httpSpec); err != nil {
					return nil, "", "", err
				}
			case models.HTTP2, models.HTTP2Fault:
				if err := d.decodeHTTP2Spec(&http2Spec); err != nil {
					return nil, "", "", err
				}
			case models.GRPC_EXPORT, models.GRPCFault:
				if err := d.decodeGRPCSpec(&grpcSpec); err != nil {
					return nil, "", "", err
				}
			case models.DNS:
				if err := d.decodeDNSSpec(&dnsSpec); err != nil {
					return nil, "", "", err
				}
			case models.GENERIC:
				if err := d.decodeGenericSpec(&genericSpec); err != nil {
					return nil, "", "", err
				}
			case models.MySQL:
				if err := d.decodeMySQLSpec(&mysqlSpec); err != nil {
					return nil, "", "", err
				}
			case models.Mongo:
				if err := d.decodeMongoSpec(&mongoSpec); err != nil {
					return nil, "", "", err
				}
			case models.PostgresV2:
				if err := d.decodePostgresV2Spec(&pg2Spec); err != nil {
					return nil, "", "", err
				}
			default:
				return nil, "", "", errFallback
			}
		case "async":
			if seen&(1<<bitAsync) != 0 {
				return nil, "", "", errFallback
			}
			seen |= 1 << bitAsync
			a, err := d.decodeAsyncMeta()
			if err != nil {
				return nil, "", "", err
			}
			async = a
		case "noise":
			if seen&(1<<bitNoise) != 0 {
				return nil, "", "", errFallback
			}
			seen |= 1 << bitNoise
			n, err := d.decodeDocNoise()
			if err != nil {
				return nil, "", "", err
			}
			noise = n
		case "last_updated":
			if seen&(1<<bitLastUpdated) != 0 {
				return nil, "", "", errFallback
			}
			seen |= 1 << bitLastUpdated
			var lu *models.LastUpdated
			if err := d.decodeSubNode(&lu); err != nil {
				return nil, "", "", err
			}
		case "curl":
			if seen&(1<<bitCurl) != 0 {
				return nil, "", "", errFallback
			}
			seen |= 1 << bitCurl
			if _, err := d.decodeString(); err != nil {
				return nil, "", "", err
			}
		case "connectionId":
			if seen&(1<<bitConnectionID) != 0 {
				return nil, "", "", errFallback
			}
			seen |= 1 << bitConnectionID
			s, err := d.decodeString()
			if err != nil {
				return nil, "", "", err
			}
			connectionID = s
		case "start":
			if seen&(1<<bitStart) != 0 {
				return nil, "", "", errFallback
			}
			seen |= 1 << bitStart
			s, err := d.decodeString()
			if err != nil {
				return nil, "", "", err
			}
			start = s
		case "variables":
			if seen&(1<<bitVariables) != 0 {
				return nil, "", "", errFallback
			}
			seen |= 1 << bitVariables
			if err := d.decodeSubNode(&variables); err != nil {
				return nil, "", "", err
			}
		case "clocks":
			if seen&(1<<bitClocks) != 0 {
				return nil, "", "", errFallback
			}
			seen |= 1 << bitClocks
			if err := d.decodeSubNode(&clocks); err != nil {
				return nil, "", "", err
			}
		case "authored":
			if seen&(1<<bitAuthored) != 0 {
				return nil, "", "", errFallback
			}
			seen |= 1 << bitAuthored
			if err := d.decodeSubNode(&authored); err != nil {
				return nil, "", "", err
			}
		case "real":
			if seen&(1<<bitReal) != 0 {
				return nil, "", "", errFallback
			}
			seen |= 1 << bitReal
			if _, err := d.decodeStringSlice(); err != nil {
				return nil, "", "", err
			}
		case "origin":
			if seen&(1<<bitOrigin) != 0 {
				return nil, "", "", errFallback
			}
			seen |= 1 << bitOrigin
			o, err := d.decodeOrigin()
			if err != nil {
				return nil, "", "", err
			}
			origin = o
		default:
			if err := d.skipUnknownKey(key, &extraUnknown); err != nil {
				return nil, "", "", err
			}
		}
	}

	// Consume DocumentEndEvent and StreamEndEvent (reject trailing multi-doc).
	if err := d.next(); err != nil || d.ev.Type != yamlstream.DocumentEndEvent {
		return nil, "", "", errFallback
	}
	if err := d.next(); err != nil || d.ev.Type != yamlstream.StreamEndEvent {
		return nil, "", "", errFallback
	}
	if !hasKind {
		return nil, "", "", errFallback
	}

	mock := models.Mock{
		Version:      version,
		Name:         name,
		Kind:         docKind,
		Noise:        noise.ValueNoise(),
		ConnectionID: connectionID,
		Start:        start,
		Origin:       origin,
	}

	switch docKind {
	case models.HTTP, models.HTTPFault:
		pkg.NormalizeLegacyZstdReq(logger, &httpSpec.Request)
		pkg.NormalizeLegacyZstdResp(logger, &httpSpec.Response)
		mock.Spec = models.MockSpec{
			Metadata:         httpSpec.Metadata,
			HTTPReq:          &httpSpec.Request,
			HTTPResp:         &httpSpec.Response,
			Created:          httpSpec.Created,
			ReqTimestampMock: httpSpec.ReqTimestampMock,
			ResTimestampMock: httpSpec.ResTimestampMock,
			Fault:            httpSpec.Fault,
		}
		mock.Kind = models.HTTP
		if !faultKindSupported(docKind, &mock, logger, rewrite) {
			return []*models.Mock{}, name, docKind, nil
		}
	case models.HTTP2, models.HTTP2Fault:
		mock.Spec = models.MockSpec{
			Metadata:         http2Spec.Metadata,
			HTTP2Req:         &http2Spec.Request,
			HTTP2Resp:        &http2Spec.Response,
			Created:          http2Spec.Created,
			ReqTimestampMock: http2Spec.ReqTimestampMock,
			ResTimestampMock: http2Spec.ResTimestampMock,
			Fault:            http2Spec.Fault,
		}
		mock.Kind = models.HTTP2
		if !faultKindSupported(docKind, &mock, logger, rewrite) {
			return []*models.Mock{}, name, docKind, nil
		}
	case models.GRPC_EXPORT, models.GRPCFault:
		mock.Spec = models.MockSpec{
			Metadata:         grpcSpec.Metadata,
			GRPCReq:          &grpcSpec.GrpcReq,
			GRPCResp:         &grpcSpec.GrpcResp,
			ReqTimestampMock: grpcSpec.ReqTimestampMock,
			ResTimestampMock: grpcSpec.ResTimestampMock,
			Fault:            grpcSpec.Fault,
		}
		mock.Kind = models.GRPC_EXPORT
		if !faultKindSupported(docKind, &mock, logger, rewrite) {
			return []*models.Mock{}, name, docKind, nil
		}
	case models.DNS:
		metadata := dnsSpec.Metadata
		if metadata == nil {
			metadata = map[string]string{}
		}
		mock.Spec = models.MockSpec{
			Metadata:         metadata,
			DNSReq:           &dnsSpec.Request,
			DNSResp:          &dnsSpec.Response,
			ReqTimestampMock: dnsSpec.ReqTimestampMock,
			ResTimestampMock: dnsSpec.ResTimestampMock,
		}
	case models.GENERIC:
		mock.Spec = models.MockSpec{
			Metadata:         genericSpec.Metadata,
			GenericRequests:  genericSpec.GenericRequests,
			GenericResponses: genericSpec.GenericResponses,
			ReqTimestampMock: genericSpec.ReqTimestampMock,
			ResTimestampMock: genericSpec.ResTimestampMock,
		}
	case models.MySQL:
		if !hasSpec {
			mysqlSpec.MySQLRequests = []mysql.Request{}
			mysqlSpec.MySQLResponses = []mysql.Response{}
		}
		mock.Spec = mysqlSpec
	case models.Mongo:
		if !hasSpec {
			mongoSpec.MongoRequests = []models.MongoRequest{}
			mongoSpec.MongoResponses = []models.MongoResponse{}
		}
		mock.Spec = mongoSpec
	case models.PostgresV2:
		if !hasSpec {
			pg2Spec.PostgresRequestsV2 = []postgres.Request{}
			pg2Spec.PostgresResponsesV2 = []postgres.Response{}
		}
		mock.Spec = pg2Spec
	default:
		return nil, "", "", errFallback
	}

	if rb := yaml.ResolveReqBodyNoise(noise); len(rb) > 0 {
		mock.Spec.ReqBodyNoise = rb
	}
	mock.Spec.Async = async
	mock.Spec.Variables = variables.Clone()
	mock.Spec.Clocks = maps.Clone(clocks)
	mock.Spec.Authored = authored.Clone()
	return []*models.Mock{&mock}, name, docKind, nil
}

func isInPlaceKind(kind models.Kind) bool {
	if hasMapperForKind(kind) {
		return false
	}
	switch kind {
	case models.HTTP, models.HTTPFault,
		models.HTTP2, models.HTTP2Fault,
		models.GRPC_EXPORT, models.GRPCFault,
		models.DNS, models.GENERIC,
		models.MySQL, models.Mongo, models.PostgresV2:
		return true
	default:
		return false
	}
}

// -- Envelope block decoders --------------------------------------------------

func (d *inPlaceDecoder) decodeAsyncMeta() (*models.AsyncMeta, error) {
	if err := d.next(); err != nil {
		return nil, err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil, nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return nil, errFallback
	}
	out := &models.AsyncMeta{}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return nil, err
		}
		if done {
			return out, nil
		}
		switch string(key) {
		case "lane":
			if seen&(1<<0) != 0 {
				return nil, errFallback
			}
			seen |= 1 << 0
			out.Lane, err = d.decodeString()
		case "seq":
			if seen&(1<<1) != 0 {
				return nil, errFallback
			}
			seen |= 1 << 1
			out.Seq, err = d.decodeInt()
		case "anchorAfter":
			if seen&(1<<2) != 0 {
				return nil, errFallback
			}
			seen |= 1 << 2
			out.AnchorAfter, err = d.decodeString()
		case "anchorPos":
			if seen&(1<<3) != 0 {
				return nil, errFallback
			}
			seen |= 1 << 3
			out.AnchorPos, err = d.decodeInt()
		case "poll":
			if seen&(1<<4) != 0 {
				return nil, errFallback
			}
			seen |= 1 << 4
			out.Poll, err = d.decodeBool()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return nil, err
		}
	}
}

func (d *inPlaceDecoder) decodeOrigin() (*models.Origin, error) {
	if err := d.next(); err != nil {
		return nil, err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil, nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return nil, errFallback
	}
	out := &models.Origin{}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return nil, err
		}
		if done {
			return out, nil
		}
		switch string(key) {
		case "clock":
			if seen&(1<<0) != 0 {
				return nil, errFallback
			}
			seen |= 1 << 0
			out.Clock, err = d.decodeString()
		case "comm":
			if seen&(1<<1) != 0 {
				return nil, errFallback
			}
			seen |= 1 << 1
			out.Comm, err = d.decodeString()
		case "exe":
			if seen&(1<<2) != 0 {
				return nil, errFallback
			}
			seen |= 1 << 2
			out.Exe, err = d.decodeString()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return nil, err
		}
	}
}

func (d *inPlaceDecoder) decodeDocNoise() (*yaml.DocNoise, error) {
	if err := d.next(); err != nil {
		return nil, err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil, nil
	}
	if d.ev.Type == yamlstream.SequenceStartEvent {
		list, err := d.decodeStringSliceFromCurrent()
		if err != nil {
			return nil, err
		}
		return &yaml.DocNoise{Value: list}, nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return nil, errFallback
	}
	out := &yaml.DocNoise{}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return nil, err
		}
		if done {
			return out, nil
		}
		switch string(key) {
		case "req":
			if seen&(1<<0) != 0 {
				return nil, errFallback
			}
			seen |= 1 << 0
			out.Req, err = d.decodeStringSlice()
		case "value":
			if seen&(1<<1) != 0 {
				return nil, errFallback
			}
			seen |= 1 << 1
			out.Value, err = d.decodeStringSlice()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return nil, err
		}
	}
}

// -- HTTP spec decoder --------------------------------------------------------

func (d *inPlaceDecoder) decodeHTTPSpec(out *models.HTTPSchema) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "metadata":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			out.Metadata, err = d.decodeStringMap()
		case "req":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			err = d.decodeHTTPReq(&out.Request)
		case "resp":
			if seen&(1<<2) != 0 {
				return errFallback
			}
			seen |= 1 << 2
			err = d.decodeHTTPResp(&out.Response)
		case "objects":
			if seen&(1<<3) != 0 {
				return errFallback
			}
			seen |= 1 << 3
			if err := d.decodeEmptyOrNullSequence(); err != nil {
				return err
			}
		case "assertions":
			if seen&(1<<4) != 0 {
				return errFallback
			}
			seen |= 1 << 4
			if err := d.decodeEmptyOrNullMapping(); err != nil {
				return err
			}
		case "created":
			if seen&(1<<5) != 0 {
				return errFallback
			}
			seen |= 1 << 5
			out.Created, err = d.decodeInt64()
		case "reqTimestampMock":
			if seen&(1<<6) != 0 {
				return errFallback
			}
			seen |= 1 << 6
			out.ReqTimestampMock, err = d.decodeTime()
		case "resTimestampMock":
			if seen&(1<<7) != 0 {
				return errFallback
			}
			seen |= 1 << 7
			out.ResTimestampMock, err = d.decodeTime()
		case "app_port":
			if seen&(1<<8) != 0 {
				return errFallback
			}
			seen |= 1 << 8
			out.AppPort, err = d.decodeUint16()
		case "client_addr":
			if seen&(1<<9) != 0 {
				return errFallback
			}
			seen |= 1 << 9
			out.ClientAddr, err = d.decodeString()
		case "fault":
			if seen&(1<<10) != 0 {
				return errFallback
			}
			seen |= 1 << 10
			err = d.decodeSubNode(&out.Fault)
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodeHTTPReq(out *models.HTTPReq) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "method":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			var s string
			s, err = d.decodeString()
			out.Method = models.Method(s)
		case "proto_major":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			out.ProtoMajor, err = d.decodeInt()
		case "proto_minor":
			if seen&(1<<2) != 0 {
				return errFallback
			}
			seen |= 1 << 2
			out.ProtoMinor, err = d.decodeInt()
		case "url":
			if seen&(1<<3) != 0 {
				return errFallback
			}
			seen |= 1 << 3
			out.URL, err = d.decodeString()
		case "url_params":
			if seen&(1<<4) != 0 {
				return errFallback
			}
			seen |= 1 << 4
			out.URLParams, err = d.decodeStringMap()
		case "header":
			if seen&(1<<5) != 0 {
				return errFallback
			}
			seen |= 1 << 5
			out.Header, err = d.decodeStringMap()
		case "body":
			if seen&(1<<6) != 0 {
				return errFallback
			}
			seen |= 1 << 6
			out.Body, err = d.decodeString()
		case "body_raw":
			if seen&(1<<7) != 0 {
				return errFallback
			}
			seen |= 1 << 7
			out.BodyRaw, err = d.decodeBinaryBytes()
		case "body_undecoded":
			if seen&(1<<8) != 0 {
				return errFallback
			}
			seen |= 1 << 8
			out.BodyUndecoded, err = d.decodeBool()
		case "body_ref":
			if seen&(1<<9) != 0 {
				return errFallback
			}
			seen |= 1 << 9
			err = d.decodeBodyRef(&out.BodyRef)
		case "binary":
			if seen&(1<<10) != 0 {
				return errFallback
			}
			seen |= 1 << 10
			out.Binary, err = d.decodeString()
		case "form":
			if seen&(1<<11) != 0 {
				return errFallback
			}
			seen |= 1 << 11
			out.Form, err = d.decodeFormDataSlice()
		case "timestamp":
			if seen&(1<<12) != 0 {
				return errFallback
			}
			seen |= 1 << 12
			out.Timestamp, err = d.decodeTime()
		case "header_line_lengths":
			if seen&(1<<13) != 0 {
				return errFallback
			}
			seen |= 1 << 13
			out.HeaderLineLengths, err = d.decodeHeaderLineLengths()
		case "raw_form_body":
			if seen&(1<<14) != 0 {
				return errFallback
			}
			seen |= 1 << 14
			out.RawFormBody, err = d.decodeBool()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodeHTTPResp(out *models.HTTPResp) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	var streamChunks []models.HTTPStreamChunk
	hasStreamBody := false
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			if hasStreamBody {
				out.ApplyStreamBody(streamChunks)
			}
			return nil
		}
		switch string(key) {
		case "status_code":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			out.StatusCode, err = d.decodeInt()
		case "header":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			out.Header, err = d.decodeStringMap()
		case "body":
			if seen&(1<<2) != 0 {
				return errFallback
			}
			seen |= 1 << 2
			if err := d.next(); err != nil {
				return err
			}
			// Streaming HTTP response bodies are YAML sequences of frames;
			// decode standard chunk sequences in place and reconstruct
			// StreamBody + legacy Body once headers are decoded.
			if d.ev.Type == yamlstream.SequenceStartEvent {
				streamChunks, err = d.decodeHTTPStreamChunksFromCurrent()
				if err != nil {
					return err
				}
				hasStreamBody = true
				break
			}
			if d.ev.Type != yamlstream.ScalarEvent {
				return errFallback
			}
			out.Body, err = d.decodeStringFromCurrent()
		case "body_raw":
			if seen&(1<<3) != 0 {
				return errFallback
			}
			seen |= 1 << 3
			out.BodyRaw, err = d.decodeBinaryBytes()
		case "body_undecoded":
			if seen&(1<<4) != 0 {
				return errFallback
			}
			seen |= 1 << 4
			out.BodyUndecoded, err = d.decodeBool()
		case "body_skipped":
			if seen&(1<<5) != 0 {
				return errFallback
			}
			seen |= 1 << 5
			out.BodySkipped, err = d.decodeBool()
		case "body_size":
			if seen&(1<<6) != 0 {
				return errFallback
			}
			seen |= 1 << 6
			out.BodySize, err = d.decodeInt64()
		case "status_message":
			if seen&(1<<7) != 0 {
				return errFallback
			}
			seen |= 1 << 7
			out.StatusMessage, err = d.decodeString()
		case "proto_major":
			if seen&(1<<8) != 0 {
				return errFallback
			}
			seen |= 1 << 8
			out.ProtoMajor, err = d.decodeInt()
		case "proto_minor":
			if seen&(1<<9) != 0 {
				return errFallback
			}
			seen |= 1 << 9
			out.ProtoMinor, err = d.decodeInt()
		case "binary":
			if seen&(1<<10) != 0 {
				return errFallback
			}
			seen |= 1 << 10
			out.Binary, err = d.decodeString()
		case "timestamp":
			if seen&(1<<11) != 0 {
				return errFallback
			}
			seen |= 1 << 11
			out.Timestamp, err = d.decodeTime()
		case "header_line_lengths":
			if seen&(1<<12) != 0 {
				return errFallback
			}
			seen |= 1 << 12
			out.HeaderLineLengths, err = d.decodeHeaderLineLengths()
		case "marks":
			if seen&(1<<13) != 0 {
				return errFallback
			}
			seen |= 1 << 13
			out.Marks, err = d.decodeHTTPAnswerMarks()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodeHTTPStreamChunksFromCurrent() ([]models.HTTPStreamChunk, error) {
	if len(d.ev.Anchor) > 0 {
		return nil, errFallback
	}
	if tag := shortTagBytes(d.ev.Tag); len(tag) > 0 && !bytes.Equal(tag, tagSeq) {
		return nil, errFallback
	}
	chunks := []models.HTTPStreamChunk{}
	for {
		if err := d.next(); err != nil {
			return nil, err
		}
		if d.ev.Type == yamlstream.SequenceEndEvent {
			return chunks, nil
		}
		if d.ev.Type != yamlstream.MappingStartEvent || len(d.ev.Anchor) > 0 {
			return nil, errFallback
		}
		if tag := shortTagBytes(d.ev.Tag); len(tag) > 0 && !bytes.Equal(tag, tagMap) {
			return nil, errFallback
		}
		var chunk models.HTTPStreamChunk
		var seenTS, seenData bool
		for {
			if err := d.next(); err != nil {
				return nil, err
			}
			if d.ev.Type == yamlstream.MappingEndEvent {
				break
			}
			if d.ev.Type != yamlstream.ScalarEvent || len(d.ev.Anchor) > 0 {
				return nil, errFallback
			}
			ktag := shortTagBytes(d.ev.Tag)
			if len(ktag) > 0 && !bytes.Equal(ktag, tagStr) {
				return nil, errFallback
			}
			switch strings.ToLower(strings.TrimSpace(string(d.ev.Value))) {
			case "ts":
				if seenTS {
					return nil, errFallback
				}
				seenTS = true
				if err := d.next(); err != nil {
					return nil, err
				}
				if d.ev.Type != yamlstream.ScalarEvent || len(d.ev.Anchor) > 0 {
					return nil, errFallback
				}
				vtag := shortTagBytes(d.ev.Tag)
				if len(vtag) > 0 && !bytes.Equal(vtag, tagStr) && !bytes.Equal(vtag, tagTimestamp) {
					return nil, errFallback
				}
				raw := strings.TrimSpace(string(d.ev.Value))
				var ts time.Time
				if raw != "" {
					if len(raw) >= 20 && raw[10] == 'T' {
						if parsed, err := parseRFC3339NanoBytes([]byte(raw)); err == nil {
							ts = parsed
						}
					}
					if ts.IsZero() {
						if parsed, err := time.Parse(time.RFC3339Nano, raw); err == nil {
							ts = parsed
						} else if parsed, err := time.Parse(time.RFC3339, raw); err == nil {
							ts = parsed
						}
					}
				}
				if !ts.IsZero() {
					chunk.TS = ts
				}
			case "data":
				if seenData {
					return nil, errFallback
				}
				seenData = true
				if err := d.next(); err != nil {
					return nil, err
				}
				if len(d.ev.Anchor) > 0 {
					return nil, errFallback
				}
				switch d.ev.Type {
				case yamlstream.ScalarEvent:
					if bytes.Equal(shortTagBytes(d.ev.Tag), tagBinary) {
						return nil, errFallback
					}
					chunk.Data = []models.HTTPStreamDataField{{
						Key:   "raw",
						Value: string(d.ev.Value),
					}}
				case yamlstream.MappingStartEvent:
					if mtag := shortTagBytes(d.ev.Tag); len(mtag) > 0 && !bytes.Equal(mtag, tagMap) {
						return nil, errFallback
					}
					fields := []models.HTTPStreamDataField{}
					for {
						if err := d.next(); err != nil {
							return nil, err
						}
						if d.ev.Type == yamlstream.MappingEndEvent {
							break
						}
						if d.ev.Type != yamlstream.ScalarEvent || len(d.ev.Anchor) > 0 {
							return nil, errFallback
						}
						if bytes.Equal(shortTagBytes(d.ev.Tag), tagBinary) {
							return nil, errFallback
						}
						fk := strings.TrimSpace(string(d.ev.Value))
						if fk == "<<" && d.ev.ScalarStyle == yamlstream.PlainScalarStyle {
							return nil, errFallback
						}
						if err := d.next(); err != nil {
							return nil, err
						}
						if d.ev.Type != yamlstream.ScalarEvent || len(d.ev.Anchor) > 0 {
							return nil, errFallback
						}
						if bytes.Equal(shortTagBytes(d.ev.Tag), tagBinary) {
							return nil, errFallback
						}
						fields = append(fields, models.HTTPStreamDataField{
							Key:   fk,
							Value: string(d.ev.Value),
						})
					}
					chunk.Data = fields
				default:
					return nil, errFallback
				}
			default:
				return nil, errFallback
			}
		}
		chunks = append(chunks, chunk)
	}
}

func (d *inPlaceDecoder) decodeBodyRef(out *models.BodyRef) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "path":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			out.Path, err = d.decodeString()
		case "size":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			out.Size, err = d.decodeInt64()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodeFormDataSlice() ([]models.FormData, error) {
	if err := d.next(); err != nil {
		return nil, err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil, nil
	}
	if d.ev.Type != yamlstream.SequenceStartEvent {
		return nil, errFallback
	}
	out := []models.FormData{}
	for {
		if err := d.next(); err != nil {
			return nil, err
		}
		if d.ev.Type == yamlstream.SequenceEndEvent {
			return out, nil
		}
		if isNullEvent(&d.ev) {
			return nil, errFallback
		}
		if d.ev.Type != yamlstream.MappingStartEvent {
			return nil, errFallback
		}
		var item models.FormData
		var seen uint64
		var extra map[string]struct{}
		for {
			key, done, err := d.nextKey()
			if err != nil {
				return nil, err
			}
			if done {
				break
			}
			switch string(key) {
			case "key":
				if seen&(1<<0) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 0
				item.Key, err = d.decodeString()
			case "values":
				if seen&(1<<1) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 1
				item.Values, err = d.decodeStringSlice()
			case "paths":
				if seen&(1<<2) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 2
				item.Paths, err = d.decodeStringSlice()
			default:
				err = d.skipUnknownKey(key, &extra)
			}
			if err != nil {
				return nil, err
			}
		}
		out = append(out, item)
	}
}

func (d *inPlaceDecoder) decodeHeaderLineLengths() (models.HeaderLineLengths, error) {
	if err := d.next(); err != nil {
		return nil, err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil, nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return nil, errFallback
	}
	out := make(models.HeaderLineLengths)
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return nil, err
		}
		if done {
			return out, nil
		}
		k := string(key)
		if _, dup := out[k]; dup {
			return nil, errFallback
		}
		v, err := d.decodeIntSlice()
		if err != nil {
			return nil, err
		}
		out[k] = v
	}
}

func (d *inPlaceDecoder) decodeHTTPAnswerMarks() (*models.HTTPAnswerMarks, error) {
	if err := d.next(); err != nil {
		return nil, err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil, nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return nil, errFallback
	}
	out := &models.HTTPAnswerMarks{}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return nil, err
		}
		if done {
			return out, nil
		}
		switch string(key) {
		case "head":
			if seen&(1<<0) != 0 {
				return nil, errFallback
			}
			seen |= 1 << 0
			out.Head, err = d.decodeTime()
		case "writes":
			if seen&(1<<1) != 0 {
				return nil, errFallback
			}
			seen |= 1 << 1
			out.Writes, err = d.decodeHTTPAnswerWriteSlice()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return nil, err
		}
	}
}

func (d *inPlaceDecoder) decodeHTTPAnswerWriteSlice() ([]models.HTTPAnswerWrite, error) {
	if err := d.next(); err != nil {
		return nil, err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil, nil
	}
	if d.ev.Type != yamlstream.SequenceStartEvent {
		return nil, errFallback
	}
	out := []models.HTTPAnswerWrite{}
	for {
		if err := d.next(); err != nil {
			return nil, err
		}
		if d.ev.Type == yamlstream.SequenceEndEvent {
			return out, nil
		}
		if isNullEvent(&d.ev) {
			return nil, errFallback
		}
		if d.ev.Type != yamlstream.MappingStartEvent {
			return nil, errFallback
		}
		var w models.HTTPAnswerWrite
		var seen uint64
		var extra map[string]struct{}
		for {
			key, done, err := d.nextKey()
			if err != nil {
				return nil, err
			}
			if done {
				break
			}
			switch string(key) {
			case "offset":
				if seen&(1<<0) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 0
				w.Offset, err = d.decodeInt()
			case "ts":
				if seen&(1<<1) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 1
				w.TS, err = d.decodeTime()
			default:
				err = d.skipUnknownKey(key, &extra)
			}
			if err != nil {
				return nil, err
			}
		}
		out = append(out, w)
	}
}

// -- HTTP2 spec decoder -------------------------------------------------------

func (d *inPlaceDecoder) decodeHTTP2Spec(out *models.HTTP2Schema) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "metadata":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			out.Metadata, err = d.decodeStringMap()
		case "req":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			err = d.decodeHTTP2Req(&out.Request)
		case "resp":
			if seen&(1<<2) != 0 {
				return errFallback
			}
			seen |= 1 << 2
			err = d.decodeHTTP2Resp(&out.Response)
		case "created":
			if seen&(1<<3) != 0 {
				return errFallback
			}
			seen |= 1 << 3
			out.Created, err = d.decodeInt64()
		case "reqTimestampMock":
			if seen&(1<<4) != 0 {
				return errFallback
			}
			seen |= 1 << 4
			out.ReqTimestampMock, err = d.decodeTime()
		case "resTimestampMock":
			if seen&(1<<5) != 0 {
				return errFallback
			}
			seen |= 1 << 5
			out.ResTimestampMock, err = d.decodeTime()
		case "fault":
			if seen&(1<<6) != 0 {
				return errFallback
			}
			seen |= 1 << 6
			err = d.decodeSubNode(&out.Fault)
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodeHTTP2Req(out *models.HTTP2Req) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "method":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			var s string
			s, err = d.decodeString()
			out.Method = models.Method(s)
		case "url":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			out.URL, err = d.decodeString()
		case "authority":
			if seen&(1<<2) != 0 {
				return errFallback
			}
			seen |= 1 << 2
			out.Authority, err = d.decodeString()
		case "scheme":
			if seen&(1<<3) != 0 {
				return errFallback
			}
			seen |= 1 << 3
			out.Scheme, err = d.decodeString()
		case "headers":
			if seen&(1<<4) != 0 {
				return errFallback
			}
			seen |= 1 << 4
			out.Headers, err = d.decodeStringMap()
		case "body":
			if seen&(1<<5) != 0 {
				return errFallback
			}
			seen |= 1 << 5
			out.Body, err = d.decodeString()
		case "timestamp":
			if seen&(1<<6) != 0 {
				return errFallback
			}
			seen |= 1 << 6
			out.Timestamp, err = d.decodeTime()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodeHTTP2Resp(out *models.HTTP2Resp) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "status_code":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			out.StatusCode, err = d.decodeInt()
		case "headers":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			out.Headers, err = d.decodeStringMap()
		case "body":
			if seen&(1<<2) != 0 {
				return errFallback
			}
			seen |= 1 << 2
			out.Body, err = d.decodeString()
		case "trailers":
			if seen&(1<<3) != 0 {
				return errFallback
			}
			seen |= 1 << 3
			out.Trailers, err = d.decodeStringMap()
		case "timestamp":
			if seen&(1<<4) != 0 {
				return errFallback
			}
			seen |= 1 << 4
			out.Timestamp, err = d.decodeTime()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

// -- gRPC spec decoder --------------------------------------------------------

func (d *inPlaceDecoder) decodeGRPCSpec(out *models.GrpcSpec) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "metadata":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			out.Metadata, err = d.decodeStringMap()
		case "grpcReq":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			err = d.decodeGRPCReq(&out.GrpcReq)
		case "grpcResp":
			if seen&(1<<2) != 0 {
				return errFallback
			}
			seen |= 1 << 2
			err = d.decodeGRPCResp(&out.GrpcResp)
		case "app_port":
			if seen&(1<<3) != 0 {
				return errFallback
			}
			seen |= 1 << 3
			out.AppPort, err = d.decodeUint16()
		case "client_addr":
			if seen&(1<<4) != 0 {
				return errFallback
			}
			seen |= 1 << 4
			out.ClientAddr, err = d.decodeString()
		case "created":
			if seen&(1<<5) != 0 {
				return errFallback
			}
			seen |= 1 << 5
			out.Created, err = d.decodeInt64()
		case "assertions":
			if seen&(1<<6) != 0 {
				return errFallback
			}
			seen |= 1 << 6
			if err := d.decodeEmptyOrNullMapping(); err != nil {
				return err
			}
		case "reqTimestampMock":
			if seen&(1<<7) != 0 {
				return errFallback
			}
			seen |= 1 << 7
			out.ReqTimestampMock, err = d.decodeTime()
		case "resTimestampMock":
			if seen&(1<<8) != 0 {
				return errFallback
			}
			seen |= 1 << 8
			out.ResTimestampMock, err = d.decodeTime()
		case "fault":
			if seen&(1<<9) != 0 {
				return errFallback
			}
			seen |= 1 << 9
			err = d.decodeSubNode(&out.Fault)
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodeGRPCReq(out *models.GrpcReq) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "headers":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			err = d.decodeGRPCHeaders(&out.Headers)
		case "body":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			err = d.decodeGRPCMsg(&out.Body)
		case "additional_messages":
			if seen&(1<<2) != 0 {
				return errFallback
			}
			seen |= 1 << 2
			out.AdditionalMessages, err = d.decodeGRPCMsgSlice()
		case "no_messages":
			if seen&(1<<3) != 0 {
				return errFallback
			}
			seen |= 1 << 3
			out.NoMessages, err = d.decodeBool()
		case "timestamp":
			if seen&(1<<4) != 0 {
				return errFallback
			}
			seen |= 1 << 4
			out.Timestamp, err = d.decodeTime()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodeGRPCResp(out *models.GrpcResp) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "headers":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			err = d.decodeGRPCHeaders(&out.Headers)
		case "body":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			err = d.decodeGRPCMsg(&out.Body)
		case "additional_messages":
			if seen&(1<<2) != 0 {
				return errFallback
			}
			seen |= 1 << 2
			out.AdditionalMessages, err = d.decodeGRPCMsgSlice()
		case "no_messages":
			if seen&(1<<3) != 0 {
				return errFallback
			}
			seen |= 1 << 3
			out.NoMessages, err = d.decodeBool()
		case "body_skipped":
			if seen&(1<<4) != 0 {
				return errFallback
			}
			seen |= 1 << 4
			out.BodySkipped, err = d.decodeBool()
		case "body_size":
			if seen&(1<<5) != 0 {
				return errFallback
			}
			seen |= 1 << 5
			out.BodySize, err = d.decodeInt64()
		case "omitted_messages":
			if seen&(1<<6) != 0 {
				return errFallback
			}
			seen |= 1 << 6
			out.OmittedMessages, err = d.decodeInt()
		case "trailers":
			if seen&(1<<7) != 0 {
				return errFallback
			}
			seen |= 1 << 7
			err = d.decodeGRPCHeaders(&out.Trailers)
		case "timestamp":
			if seen&(1<<8) != 0 {
				return errFallback
			}
			seen |= 1 << 8
			out.Timestamp, err = d.decodeTime()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodeGRPCHeaders(out *models.GrpcHeaders) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "pseudo_headers":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			out.PseudoHeaders, err = d.decodeStringMap()
		case "ordinary_headers":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			out.OrdinaryHeaders, err = d.decodeStringMap()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodeGRPCMsg(out *models.GrpcLengthPrefixedMessage) error {
	if err := d.next(); err != nil {
		return err
	}
	return d.decodeGRPCMsgFromCurrent(out)
}

func (d *inPlaceDecoder) decodeGRPCMsgFromCurrent(out *models.GrpcLengthPrefixedMessage) error {
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "compression_flag":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			out.CompressionFlag, err = d.decodeUint()
		case "message_length":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			out.MessageLength, err = d.decodeUint32()
		case "decoded_data":
			if seen&(1<<2) != 0 {
				return errFallback
			}
			seen |= 1 << 2
			out.DecodedData, err = d.decodeString()
		case "seq":
			if seen&(1<<3) != 0 {
				return errFallback
			}
			seen |= 1 << 3
			out.Seq, err = d.decodeUint32()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodeGRPCMsgSlice() ([]models.GrpcLengthPrefixedMessage, error) {
	if err := d.next(); err != nil {
		return nil, err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil, nil
	}
	if d.ev.Type != yamlstream.SequenceStartEvent {
		return nil, errFallback
	}
	out := []models.GrpcLengthPrefixedMessage{}
	for {
		if err := d.next(); err != nil {
			return nil, err
		}
		if d.ev.Type == yamlstream.SequenceEndEvent {
			return out, nil
		}
		if isNullEvent(&d.ev) {
			return nil, errFallback
		}
		var item models.GrpcLengthPrefixedMessage
		if err := d.decodeGRPCMsgFromCurrent(&item); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
}

// -- DNS spec decoder ---------------------------------------------------------

func (d *inPlaceDecoder) decodeDNSSpec(out *models.DNSSchema) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "fault":
			// Non-fault kind carrying a fault: key falls back to yamlSpecFault + faultSupported.
			return errFallback
		case "metadata":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			out.Metadata, err = d.decodeStringMap()
		case "request":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			err = d.decodeDNSReq(&out.Request)
		case "response":
			if seen&(1<<2) != 0 {
				return errFallback
			}
			seen |= 1 << 2
			err = d.decodeDNSResp(&out.Response)
		case "reqTimestampMock":
			if seen&(1<<3) != 0 {
				return errFallback
			}
			seen |= 1 << 3
			out.ReqTimestampMock, err = d.decodeTime()
		case "resTimestampMock":
			if seen&(1<<4) != 0 {
				return errFallback
			}
			seen |= 1 << 4
			out.ResTimestampMock, err = d.decodeTime()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodeDNSReq(out *models.DNSReq) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "name":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			out.Name, err = d.decodeString()
		case "qtype":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			out.Qtype, err = d.decodeUint16()
		case "qclass":
			if seen&(1<<2) != 0 {
				return errFallback
			}
			seen |= 1 << 2
			out.Qclass, err = d.decodeUint16()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodeDNSResp(out *models.DNSResp) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "rcode":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			out.Rcode, err = d.decodeInt()
		case "authoritative":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			out.Authoritative, err = d.decodeBool()
		case "recursionAvailable":
			if seen&(1<<2) != 0 {
				return errFallback
			}
			seen |= 1 << 2
			out.RecursionAvailable, err = d.decodeBool()
		case "truncated":
			if seen&(1<<3) != 0 {
				return errFallback
			}
			seen |= 1 << 3
			out.Truncated, err = d.decodeBool()
		case "answers":
			if seen&(1<<4) != 0 {
				return errFallback
			}
			seen |= 1 << 4
			out.Answers, err = d.decodeStringSlice()
		case "ns":
			if seen&(1<<5) != 0 {
				return errFallback
			}
			seen |= 1 << 5
			out.Ns, err = d.decodeStringSlice()
		case "extra":
			if seen&(1<<6) != 0 {
				return errFallback
			}
			seen |= 1 << 6
			out.Extra, err = d.decodeStringSlice()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

// -- Generic spec decoder -----------------------------------------------------

func (d *inPlaceDecoder) decodeGenericSpec(out *models.GenericSchema) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "fault":
			return errFallback
		case "metadata":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			out.Metadata, err = d.decodeStringMap()
		case "genericrequests":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			out.GenericRequests, err = d.decodePayloadSlice()
		case "genericresponses":
			if seen&(1<<2) != 0 {
				return errFallback
			}
			seen |= 1 << 2
			out.GenericResponses, err = d.decodePayloadSlice()
		case "reqtimestampmock":
			if seen&(1<<3) != 0 {
				return errFallback
			}
			seen |= 1 << 3
			out.ReqTimestampMock, err = d.decodeTime()
		case "restimestampmock":
			if seen&(1<<4) != 0 {
				return errFallback
			}
			seen |= 1 << 4
			out.ResTimestampMock, err = d.decodeTime()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodePayloadSlice() ([]models.Payload, error) {
	if err := d.next(); err != nil {
		return nil, err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil, nil
	}
	if d.ev.Type != yamlstream.SequenceStartEvent {
		return nil, errFallback
	}
	out := []models.Payload{}
	for {
		if err := d.next(); err != nil {
			return nil, err
		}
		if d.ev.Type == yamlstream.SequenceEndEvent {
			return out, nil
		}
		if isNullEvent(&d.ev) {
			return nil, errFallback
		}
		if d.ev.Type != yamlstream.MappingStartEvent {
			return nil, errFallback
		}
		var item models.Payload
		var seen uint64
		var extra map[string]struct{}
		for {
			key, done, err := d.nextKey()
			if err != nil {
				return nil, err
			}
			if done {
				break
			}
			switch string(key) {
			case "origin":
				if seen&(1<<0) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 0
				var s string
				s, err = d.decodeString()
				item.Origin = models.OriginType(s)
			case "message":
				if seen&(1<<1) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 1
				item.Message, err = d.decodeOutputBinarySlice()
			default:
				err = d.skipUnknownKey(key, &extra)
			}
			if err != nil {
				return nil, err
			}
		}
		out = append(out, item)
	}
}

func (d *inPlaceDecoder) decodeOutputBinarySlice() ([]models.OutputBinary, error) {
	if err := d.next(); err != nil {
		return nil, err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil, nil
	}
	if d.ev.Type != yamlstream.SequenceStartEvent {
		return nil, errFallback
	}
	out := []models.OutputBinary{}
	for {
		if err := d.next(); err != nil {
			return nil, err
		}
		if d.ev.Type == yamlstream.SequenceEndEvent {
			return out, nil
		}
		if isNullEvent(&d.ev) {
			return nil, errFallback
		}
		if d.ev.Type != yamlstream.MappingStartEvent {
			return nil, errFallback
		}
		var item models.OutputBinary
		var seen uint64
		var extra map[string]struct{}
		for {
			key, done, err := d.nextKey()
			if err != nil {
				return nil, err
			}
			if done {
				break
			}
			switch string(key) {
			case "type":
				if seen&(1<<0) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 0
				item.Type, err = d.decodeString()
			case "data":
				if seen&(1<<1) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 1
				item.Data, err = d.decodeString()
			default:
				err = d.skipUnknownKey(key, &extra)
			}
			if err != nil {
				return nil, err
			}
		}
		out = append(out, item)
	}
}

// -- MySQL spec decoder -------------------------------------------------------

func (d *inPlaceDecoder) decodeMySQLSpec(out *models.MockSpec) error {
	out.MySQLRequests = []mysql.Request{}
	out.MySQLResponses = []mysql.Response{}

	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "fault":
			return errFallback
		case "metadata":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			out.Metadata, err = d.decodeStringMap()
		case "requests":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			out.MySQLRequests, err = d.decodeMySQLRequests()
		case "responses":
			if seen&(1<<2) != 0 {
				return errFallback
			}
			seen |= 1 << 2
			out.MySQLResponses, err = d.decodeMySQLResponses()
		case "created":
			if seen&(1<<3) != 0 {
				return errFallback
			}
			seen |= 1 << 3
			out.Created, err = d.decodeInt64()
		case "reqtimestampmock":
			if seen&(1<<4) != 0 {
				return errFallback
			}
			seen |= 1 << 4
			out.ReqTimestampMock, err = d.decodeTime()
		case "restimestampmock":
			if seen&(1<<5) != 0 {
				return errFallback
			}
			seen |= 1 << 5
			out.ResTimestampMock, err = d.decodeTime()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodeMySQLRequests() ([]mysql.Request, error) {
	if err := d.next(); err != nil {
		return nil, err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return []mysql.Request{}, nil
	}
	if d.ev.Type != yamlstream.SequenceStartEvent {
		return nil, errFallback
	}
	out := []mysql.Request{}
	for {
		if err := d.next(); err != nil {
			return nil, err
		}
		if d.ev.Type == yamlstream.SequenceEndEvent {
			return out, nil
		}
		if d.ev.Type != yamlstream.MappingStartEvent {
			return nil, errFallback
		}
		var req mysql.Request
		var seen uint64
		var extra map[string]struct{}
		hasMessage := false
		for {
			key, done, err := d.nextKey()
			if err != nil {
				return nil, err
			}
			if done {
				break
			}
			switch string(key) {
			case "header":
				if seen&(1<<0) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 0
				req.Header, err = d.decodeMySQLPacketInfo()
			case "meta":
				if seen&(1<<1) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 1
				req.Meta, err = d.decodeStringMap()
			case "message":
				if seen&(1<<2) != 0 || req.Header == nil {
					// Duplicate message or message-before-header: fall back.
					return nil, errFallback
				}
				seen |= 1 << 2
				hasMessage = true
				req.Message, err = d.decodeMySQLRequestMessage(req.Header.Type)
			default:
				err = d.skipUnknownKey(key, &extra)
			}
			if err != nil {
				return nil, err
			}
		}
		if req.Header == nil {
			return nil, errFallback
		}
		if !hasMessage {
			req.Message = defaultMySQLRequestMessage(req.Header.Type)
		}
		out = append(out, req)
	}
}

func (d *inPlaceDecoder) decodeMySQLResponses() ([]mysql.Response, error) {
	if err := d.next(); err != nil {
		return nil, err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return []mysql.Response{}, nil
	}
	if d.ev.Type != yamlstream.SequenceStartEvent {
		return nil, errFallback
	}
	out := []mysql.Response{}
	for {
		if err := d.next(); err != nil {
			return nil, err
		}
		if d.ev.Type == yamlstream.SequenceEndEvent {
			return out, nil
		}
		if d.ev.Type != yamlstream.MappingStartEvent {
			return nil, errFallback
		}
		var resp mysql.Response
		var seen uint64
		var extra map[string]struct{}
		hasMessage := false
		for {
			key, done, err := d.nextKey()
			if err != nil {
				return nil, err
			}
			if done {
				break
			}
			switch string(key) {
			case "header":
				if seen&(1<<0) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 0
				resp.Header, err = d.decodeMySQLPacketInfo()
			case "meta":
				if seen&(1<<1) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 1
				resp.Meta, err = d.decodeStringMap()
			case "message":
				if seen&(1<<2) != 0 || resp.Header == nil {
					// Duplicate message or message-before-header: fall back.
					return nil, errFallback
				}
				seen |= 1 << 2
				hasMessage = true
				resp.Message, err = d.decodeMySQLResponseMessage(resp.Header.Type)
			default:
				err = d.skipUnknownKey(key, &extra)
			}
			if err != nil {
				return nil, err
			}
		}
		if resp.Header == nil {
			return nil, errFallback
		}
		if !hasMessage {
			resp.Message = defaultMySQLResponseMessage(resp.Header.Type)
		}
		out = append(out, resp)
	}
}

func (d *inPlaceDecoder) decodeMySQLPacketInfo() (*mysql.PacketInfo, error) {
	if err := d.next(); err != nil {
		return nil, err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil, nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return nil, errFallback
	}
	out := &mysql.PacketInfo{}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return nil, err
		}
		if done {
			return out, nil
		}
		switch string(key) {
		case "header":
			if seen&(1<<0) != 0 {
				return nil, errFallback
			}
			seen |= 1 << 0
			out.Header, err = d.decodeMySQLHeaderPtr()
		case "packet_type":
			if seen&(1<<1) != 0 {
				return nil, errFallback
			}
			seen |= 1 << 1
			out.Type, err = d.decodeString()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return nil, err
		}
	}
}

func (d *inPlaceDecoder) decodeMySQLHeaderPtr() (*mysql.Header, error) {
	if err := d.next(); err != nil {
		return nil, err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil, nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return nil, errFallback
	}
	out := &mysql.Header{}
	if err := d.decodeMySQLHeaderBody(out); err != nil {
		return nil, err
	}
	return out, nil
}

func (d *inPlaceDecoder) decodeMySQLHeader(out *mysql.Header) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	return d.decodeMySQLHeaderBody(out)
}

func (d *inPlaceDecoder) decodeMySQLHeaderBody(out *mysql.Header) error {
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "payload_length":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			out.PayloadLength, err = d.decodeUint32()
		case "sequence_id":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			out.SequenceID, err = d.decodeUint8()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func defaultMySQLRequestMessage(pktType string) any {
	switch pktType {
	case mysql.SSLRequest:
		return &mysql.SSLRequestPacket{}
	case mysql.HandshakeResponse41:
		return &mysql.HandshakeResponse41Packet{}
	case mysql.CachingSha2PasswordToString(mysql.RequestPublicKey),
		mysql.EncryptedPassword,
		mysql.PlainPassword:
		return ""
	case mysql.CommandStatusToString(mysql.COM_QUIT):
		return &mysql.QuitPacket{}
	case mysql.CommandStatusToString(mysql.COM_INIT_DB):
		return &mysql.InitDBPacket{}
	case mysql.CommandStatusToString(mysql.COM_STATISTICS):
		return &mysql.StatisticsPacket{}
	case mysql.CommandStatusToString(mysql.COM_DEBUG):
		return &mysql.DebugPacket{}
	case mysql.CommandStatusToString(mysql.COM_PING):
		return &mysql.PingPacket{}
	case mysql.CommandStatusToString(mysql.COM_CHANGE_USER):
		return &mysql.ChangeUserPacket{}
	case mysql.CommandStatusToString(mysql.COM_RESET_CONNECTION):
		return &mysql.ResetConnectionPacket{}
	case mysql.CommandStatusToString(mysql.COM_QUERY):
		return &mysql.QueryPacket{}
	case mysql.CommandStatusToString(mysql.COM_STMT_PREPARE):
		return &mysql.StmtPreparePacket{}
	case mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE):
		return &mysql.StmtExecutePacket{}
	case mysql.CommandStatusToString(mysql.COM_STMT_CLOSE):
		return &mysql.StmtClosePacket{}
	case mysql.CommandStatusToString(mysql.COM_STMT_RESET):
		return &mysql.StmtResetPacket{}
	case mysql.CommandStatusToString(mysql.COM_STMT_SEND_LONG_DATA):
		return &mysql.StmtSendLongDataPacket{}
	default:
		return nil
	}
}

func defaultMySQLResponseMessage(pktType string) any {
	switch pktType {
	case mysql.StatusToString(mysql.EOF):
		return &mysql.EOFPacket{}
	case mysql.StatusToString(mysql.ERR):
		return &mysql.ERRPacket{}
	case mysql.StatusToString(mysql.OK):
		return &mysql.OKPacket{}
	case mysql.AuthStatusToString(mysql.HandshakeV10):
		return &mysql.HandshakeV10Packet{}
	case mysql.AuthStatusToString(mysql.AuthSwitchRequest):
		return &mysql.AuthSwitchRequestPacket{}
	case mysql.AuthStatusToString(mysql.AuthMoreData):
		return &mysql.AuthMoreDataPacket{}
	case mysql.AuthStatusToString(mysql.AuthNextFactor):
		return &mysql.AuthNextFactorPacket{}
	case mysql.COM_STMT_PREPARE_OK:
		return &mysql.StmtPrepareOkPacket{}
	case string(mysql.Text):
		return &mysql.TextResultSet{}
	case string(mysql.Binary):
		return &mysql.BinaryProtocolResultSet{}
	default:
		return nil
	}
}

func (d *inPlaceDecoder) decodeMySQLRequestMessage(pktType string) (any, error) {
	switch pktType {
	case mysql.SSLRequest:
		msg := &mysql.SSLRequestPacket{}
		if err := d.decodeMySQLSSLRequest(msg); err != nil {
			return nil, err
		}
		return msg, nil
	case mysql.HandshakeResponse41:
		msg := &mysql.HandshakeResponse41Packet{}
		if err := d.decodeMySQLHandshakeResp41(msg); err != nil {
			return nil, err
		}
		return msg, nil
	case mysql.CachingSha2PasswordToString(mysql.RequestPublicKey),
		mysql.EncryptedPassword,
		mysql.PlainPassword:
		return d.decodeString()
	case mysql.CommandStatusToString(mysql.COM_QUIT):
		msg := &mysql.QuitPacket{}
		if err := d.decodeMySQLCommandOnly(&msg.Command); err != nil {
			return nil, err
		}
		return msg, nil
	case mysql.CommandStatusToString(mysql.COM_INIT_DB):
		msg := &mysql.InitDBPacket{}
		if err := d.decodeMySQLInitDB(msg); err != nil {
			return nil, err
		}
		return msg, nil
	case mysql.CommandStatusToString(mysql.COM_STATISTICS):
		msg := &mysql.StatisticsPacket{}
		if err := d.decodeMySQLCommandOnly(&msg.Command); err != nil {
			return nil, err
		}
		return msg, nil
	case mysql.CommandStatusToString(mysql.COM_DEBUG):
		msg := &mysql.DebugPacket{}
		if err := d.decodeMySQLCommandOnly(&msg.Command); err != nil {
			return nil, err
		}
		return msg, nil
	case mysql.CommandStatusToString(mysql.COM_PING):
		msg := &mysql.PingPacket{}
		if err := d.decodeMySQLCommandOnly(&msg.Command); err != nil {
			return nil, err
		}
		return msg, nil
	case mysql.CommandStatusToString(mysql.COM_CHANGE_USER):
		msg := &mysql.ChangeUserPacket{}
		if err := d.decodeMySQLCommandOnly(&msg.Command); err != nil {
			return nil, err
		}
		return msg, nil
	case mysql.CommandStatusToString(mysql.COM_RESET_CONNECTION):
		msg := &mysql.ResetConnectionPacket{}
		if err := d.decodeMySQLCommandOnly(&msg.Command); err != nil {
			return nil, err
		}
		return msg, nil
	case mysql.CommandStatusToString(mysql.COM_QUERY):
		msg := &mysql.QueryPacket{}
		if err := d.decodeMySQLQuery(msg); err != nil {
			return nil, err
		}
		return msg, nil
	case mysql.CommandStatusToString(mysql.COM_STMT_PREPARE):
		msg := &mysql.StmtPreparePacket{}
		if err := d.decodeMySQLStmtPrepare(msg); err != nil {
			return nil, err
		}
		return msg, nil
	case mysql.CommandStatusToString(mysql.COM_STMT_EXECUTE):
		msg := &mysql.StmtExecutePacket{}
		if err := d.decodeMySQLStmtExecute(msg); err != nil {
			return nil, err
		}
		return msg, nil
	case mysql.CommandStatusToString(mysql.COM_STMT_CLOSE):
		msg := &mysql.StmtClosePacket{}
		if err := d.decodeMySQLStatusStmtID(&msg.Status, &msg.StatementID); err != nil {
			return nil, err
		}
		return msg, nil
	case mysql.CommandStatusToString(mysql.COM_STMT_RESET):
		msg := &mysql.StmtResetPacket{}
		if err := d.decodeMySQLStatusStmtID(&msg.Status, &msg.StatementID); err != nil {
			return nil, err
		}
		return msg, nil
	case mysql.CommandStatusToString(mysql.COM_STMT_SEND_LONG_DATA):
		msg := &mysql.StmtSendLongDataPacket{}
		if err := d.decodeMySQLStmtSendLongData(msg); err != nil {
			return nil, err
		}
		return msg, nil
	default:
		if err := d.skipValue(); err != nil {
			return nil, err
		}
		return nil, nil
	}
}

func (d *inPlaceDecoder) decodeMySQLResponseMessage(pktType string) (any, error) {
	switch pktType {
	case mysql.StatusToString(mysql.EOF):
		msg := &mysql.EOFPacket{}
		if err := d.decodeMySQLEOF(msg); err != nil {
			return nil, err
		}
		return msg, nil
	case mysql.StatusToString(mysql.ERR):
		msg := &mysql.ERRPacket{}
		if err := d.decodeMySQLERR(msg); err != nil {
			return nil, err
		}
		return msg, nil
	case mysql.StatusToString(mysql.OK):
		msg := &mysql.OKPacket{}
		if err := d.decodeMySQLOK(msg); err != nil {
			return nil, err
		}
		return msg, nil
	case mysql.AuthStatusToString(mysql.HandshakeV10):
		msg := &mysql.HandshakeV10Packet{}
		if err := d.decodeMySQLHandshakeV10(msg); err != nil {
			return nil, err
		}
		return msg, nil
	case mysql.AuthStatusToString(mysql.AuthSwitchRequest):
		msg := &mysql.AuthSwitchRequestPacket{}
		if err := d.decodeMySQLAuthSwitchReq(msg); err != nil {
			return nil, err
		}
		return msg, nil
	case mysql.AuthStatusToString(mysql.AuthMoreData):
		msg := &mysql.AuthMoreDataPacket{}
		if err := d.decodeMySQLAuthMoreData(msg); err != nil {
			return nil, err
		}
		return msg, nil
	case mysql.AuthStatusToString(mysql.AuthNextFactor):
		msg := &mysql.AuthNextFactorPacket{}
		if err := d.decodeMySQLAuthNextFactor(msg); err != nil {
			return nil, err
		}
		return msg, nil
	case mysql.COM_STMT_PREPARE_OK:
		msg := &mysql.StmtPrepareOkPacket{}
		if err := d.decodeMySQLStmtPrepareOK(msg); err != nil {
			return nil, err
		}
		return msg, nil
	case string(mysql.Text):
		msg := &mysql.TextResultSet{}
		if err := d.decodeMySQLTextResultSet(msg); err != nil {
			return nil, err
		}
		return msg, nil
	case string(mysql.Binary):
		msg := &mysql.BinaryProtocolResultSet{}
		if err := d.decodeMySQLBinaryResultSet(msg); err != nil {
			return nil, err
		}
		return msg, nil
	default:
		if err := d.skipValue(); err != nil {
			return nil, err
		}
		return nil, nil
	}
}

func (d *inPlaceDecoder) decodeMySQLCommandOnly(cmd *byte) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		if string(key) == "command" {
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			*cmd, err = d.decodeUint8()
		} else {
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodeMySQLInitDB(out *mysql.InitDBPacket) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "command":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			out.Command, err = d.decodeUint8()
		case "schema":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			out.Schema, err = d.decodeString()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodeMySQLStatusStmtID(status *byte, stmtID *uint32) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "status":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			*status, err = d.decodeUint8()
		case "statement_id":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			*stmtID, err = d.decodeUint32()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodeMySQLSSLRequest(out *mysql.SSLRequestPacket) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "capability_flags":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			out.CapabilityFlags, err = d.decodeUint32()
		case "max_packet_size":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			out.MaxPacketSize, err = d.decodeUint32()
		case "character_set":
			if seen&(1<<2) != 0 {
				return errFallback
			}
			seen |= 1 << 2
			out.CharacterSet, err = d.decodeUint8()
		case "filler":
			if seen&(1<<3) != 0 {
				return errFallback
			}
			seen |= 1 << 3
			out.Filler, err = d.decodeByteArray23()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodeMySQLHandshakeResp41(out *mysql.HandshakeResponse41Packet) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "capability_flags":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			out.CapabilityFlags, err = d.decodeUint32()
		case "max_packet_size":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			out.MaxPacketSize, err = d.decodeUint32()
		case "character_set":
			if seen&(1<<2) != 0 {
				return errFallback
			}
			seen |= 1 << 2
			out.CharacterSet, err = d.decodeUint8()
		case "filler":
			if seen&(1<<3) != 0 {
				return errFallback
			}
			seen |= 1 << 3
			out.Filler, err = d.decodeByteArray23()
		case "username":
			if seen&(1<<4) != 0 {
				return errFallback
			}
			seen |= 1 << 4
			out.Username, err = d.decodeString()
		case "auth_response":
			if seen&(1<<5) != 0 {
				return errFallback
			}
			seen |= 1 << 5
			out.AuthResponse, err = d.decodeByteSlice()
		case "database":
			if seen&(1<<6) != 0 {
				return errFallback
			}
			seen |= 1 << 6
			out.Database, err = d.decodeString()
		case "auth_plugin_name":
			if seen&(1<<7) != 0 {
				return errFallback
			}
			seen |= 1 << 7
			out.AuthPluginName, err = d.decodeString()
		case "connection_attributes":
			if seen&(1<<8) != 0 {
				return errFallback
			}
			seen |= 1 << 8
			out.ConnectionAttributes, err = d.decodeStringMap()
		case "zstdcompressionlevel":
			if seen&(1<<9) != 0 {
				return errFallback
			}
			seen |= 1 << 9
			out.ZstdCompressionLevel, err = d.decodeUint8()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodeMySQLQuery(out *mysql.QueryPacket) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "command":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			out.Command, err = d.decodeUint8()
		case "parameter_count":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			out.ParameterCount, err = d.decodeInt()
		case "null_bitmap":
			if seen&(1<<2) != 0 {
				return errFallback
			}
			seen |= 1 << 2
			out.NullBitmap, err = d.decodeByteSlice()
		case "new_params_bind_flag":
			if seen&(1<<3) != 0 {
				return errFallback
			}
			seen |= 1 << 3
			out.NewParamsBindFlag, err = d.decodeUint8()
		case "parameters":
			if seen&(1<<4) != 0 {
				return errFallback
			}
			seen |= 1 << 4
			out.Parameters, err = d.decodeMySQLParameterSlice()
		case "query":
			if seen&(1<<5) != 0 {
				return errFallback
			}
			seen |= 1 << 5
			out.Query, err = d.decodeString()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodeMySQLStmtPrepare(out *mysql.StmtPreparePacket) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "command":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			out.Command, err = d.decodeUint8()
		case "query":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			out.Query, err = d.decodeString()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodeMySQLStmtExecute(out *mysql.StmtExecutePacket) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "status":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			out.Status, err = d.decodeUint8()
		case "statement_id":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			out.StatementID, err = d.decodeUint32()
		case "flags":
			if seen&(1<<2) != 0 {
				return errFallback
			}
			seen |= 1 << 2
			out.Flags, err = d.decodeUint8()
		case "iteration_count":
			if seen&(1<<3) != 0 {
				return errFallback
			}
			seen |= 1 << 3
			out.IterationCount, err = d.decodeUint32()
		case "parameter_count":
			if seen&(1<<4) != 0 {
				return errFallback
			}
			seen |= 1 << 4
			out.ParameterCount, err = d.decodeInt()
		case "null_bitmap":
			if seen&(1<<5) != 0 {
				return errFallback
			}
			seen |= 1 << 5
			out.NullBitmap, err = d.decodeByteSlice()
		case "new_params_bind_flag":
			if seen&(1<<6) != 0 {
				return errFallback
			}
			seen |= 1 << 6
			out.NewParamsBindFlag, err = d.decodeUint8()
		case "parameters":
			if seen&(1<<7) != 0 {
				return errFallback
			}
			seen |= 1 << 7
			out.Parameters, err = d.decodeMySQLParameterSlice()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodeMySQLStmtSendLongData(out *mysql.StmtSendLongDataPacket) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "status":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			out.Status, err = d.decodeUint8()
		case "statement_id":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			out.StatementID, err = d.decodeUint32()
		case "parameter_id":
			if seen&(1<<2) != 0 {
				return errFallback
			}
			seen |= 1 << 2
			out.ParameterID, err = d.decodeUint16()
		case "data":
			if seen&(1<<3) != 0 {
				return errFallback
			}
			seen |= 1 << 3
			out.Data, err = d.decodeByteSlice()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodeMySQLParameterSlice() ([]mysql.Parameter, error) {
	if err := d.next(); err != nil {
		return nil, err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil, nil
	}
	if d.ev.Type != yamlstream.SequenceStartEvent {
		return nil, errFallback
	}
	out := []mysql.Parameter{}
	for {
		if err := d.next(); err != nil {
			return nil, err
		}
		if d.ev.Type == yamlstream.SequenceEndEvent {
			return out, nil
		}
		if isNullEvent(&d.ev) {
			return nil, errFallback
		}
		if d.ev.Type != yamlstream.MappingStartEvent {
			return nil, errFallback
		}
		var item mysql.Parameter
		var seen uint64
		var extra map[string]struct{}
		for {
			key, done, err := d.nextKey()
			if err != nil {
				return nil, err
			}
			if done {
				break
			}
			switch string(key) {
			case "type":
				if seen&(1<<0) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 0
				item.Type, err = d.decodeUint16()
			case "unsigned":
				if seen&(1<<1) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 1
				item.Unsigned, err = d.decodeBool()
			case "name":
				if seen&(1<<2) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 2
				item.Name, err = d.decodeString()
			case "value":
				if seen&(1<<3) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 3
				item.Value, err = d.decodeAny(0)
			default:
				err = d.skipUnknownKey(key, &extra)
			}
			if err != nil {
				return nil, err
			}
		}
		out = append(out, item)
	}
}

func (d *inPlaceDecoder) decodeMySQLEOF(out *mysql.EOFPacket) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "header":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			out.Header, err = d.decodeUint8()
		case "warnings":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			out.Warnings, err = d.decodeUint16()
		case "status_flags":
			if seen&(1<<2) != 0 {
				return errFallback
			}
			seen |= 1 << 2
			out.StatusFlags, err = d.decodeUint16()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodeMySQLERR(out *mysql.ERRPacket) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "header":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			out.Header, err = d.decodeUint8()
		case "error_code":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			out.ErrorCode, err = d.decodeUint16()
		case "sql_state_marker":
			if seen&(1<<2) != 0 {
				return errFallback
			}
			seen |= 1 << 2
			out.SQLStateMarker, err = d.decodeString()
		case "sql_state":
			if seen&(1<<3) != 0 {
				return errFallback
			}
			seen |= 1 << 3
			out.SQLState, err = d.decodeString()
		case "error_message":
			if seen&(1<<4) != 0 {
				return errFallback
			}
			seen |= 1 << 4
			out.ErrorMessage, err = d.decodeString()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodeMySQLOK(out *mysql.OKPacket) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "header":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			out.Header, err = d.decodeUint8()
		case "affected_rows":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			out.AffectedRows, err = d.decodeUint64()
		case "last_insert_id":
			if seen&(1<<2) != 0 {
				return errFallback
			}
			seen |= 1 << 2
			out.LastInsertID, err = d.decodeUint64()
		case "status_flags":
			if seen&(1<<3) != 0 {
				return errFallback
			}
			seen |= 1 << 3
			out.StatusFlags, err = d.decodeUint16()
		case "warnings":
			if seen&(1<<4) != 0 {
				return errFallback
			}
			seen |= 1 << 4
			out.Warnings, err = d.decodeUint16()
		case "info":
			if seen&(1<<5) != 0 {
				return errFallback
			}
			seen |= 1 << 5
			out.Info, err = d.decodeString()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodeMySQLHandshakeV10(out *mysql.HandshakeV10Packet) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "protocol_version":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			out.ProtocolVersion, err = d.decodeUint8()
		case "server_version":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			out.ServerVersion, err = d.decodeString()
		case "connection_id":
			if seen&(1<<2) != 0 {
				return errFallback
			}
			seen |= 1 << 2
			out.ConnectionID, err = d.decodeUint32()
		case "auth_plugin_data":
			if seen&(1<<3) != 0 {
				return errFallback
			}
			seen |= 1 << 3
			out.AuthPluginData, err = d.decodeByteSlice()
		case "filler":
			if seen&(1<<4) != 0 {
				return errFallback
			}
			seen |= 1 << 4
			out.Filler, err = d.decodeUint8()
		case "capability_flags":
			if seen&(1<<5) != 0 {
				return errFallback
			}
			seen |= 1 << 5
			out.CapabilityFlags, err = d.decodeUint32()
		case "character_set":
			if seen&(1<<6) != 0 {
				return errFallback
			}
			seen |= 1 << 6
			out.CharacterSet, err = d.decodeUint8()
		case "status_flags":
			if seen&(1<<7) != 0 {
				return errFallback
			}
			seen |= 1 << 7
			out.StatusFlags, err = d.decodeUint16()
		case "mariadb_capabilities":
			if seen&(1<<8) != 0 {
				return errFallback
			}
			seen |= 1 << 8
			out.MariaDBCapabilities, err = d.decodeUint32()
		case "auth_plugin_name":
			if seen&(1<<9) != 0 {
				return errFallback
			}
			seen |= 1 << 9
			out.AuthPluginName, err = d.decodeString()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodeMySQLAuthSwitchReq(out *mysql.AuthSwitchRequestPacket) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "status_tag":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			out.StatusTag, err = d.decodeUint8()
		case "plugin_name":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			out.PluginName, err = d.decodeString()
		case "plugin_data":
			if seen&(1<<2) != 0 {
				return errFallback
			}
			seen |= 1 << 2
			out.PluginData, err = d.decodeString()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodeMySQLAuthMoreData(out *mysql.AuthMoreDataPacket) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "status_tag":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			out.StatusTag, err = d.decodeUint8()
		case "data":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			out.Data, err = d.decodeString()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodeMySQLAuthNextFactor(out *mysql.AuthNextFactorPacket) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "packet_type":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			out.PacketType, err = d.decodeUint8()
		case "plugin_name":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			out.PluginName, err = d.decodeString()
		case "plugin_data":
			if seen&(1<<2) != 0 {
				return errFallback
			}
			seen |= 1 << 2
			out.PluginData, err = d.decodeString()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodeMySQLStmtPrepareOK(out *mysql.StmtPrepareOkPacket) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "status":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			out.Status, err = d.decodeUint8()
		case "statement_id":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			out.StatementID, err = d.decodeUint32()
		case "num_columns":
			if seen&(1<<2) != 0 {
				return errFallback
			}
			seen |= 1 << 2
			out.NumColumns, err = d.decodeUint16()
		case "num_params":
			if seen&(1<<3) != 0 {
				return errFallback
			}
			seen |= 1 << 3
			out.NumParams, err = d.decodeUint16()
		case "filler":
			if seen&(1<<4) != 0 {
				return errFallback
			}
			seen |= 1 << 4
			out.Filler, err = d.decodeUint8()
		case "warning_available":
			if seen&(1<<5) != 0 {
				return errFallback
			}
			seen |= 1 << 5
			out.WarningAvailable, err = d.decodeBool()
		case "warning_count":
			if seen&(1<<6) != 0 {
				return errFallback
			}
			seen |= 1 << 6
			out.WarningCount, err = d.decodeUint16()
		case "meta_follows_available":
			if seen&(1<<7) != 0 {
				return errFallback
			}
			seen |= 1 << 7
			out.MetaFollowsAvailable, err = d.decodeBool()
		case "meta_follows":
			if seen&(1<<8) != 0 {
				return errFallback
			}
			seen |= 1 << 8
			out.MetaFollows, err = d.decodeUint8()
		case "param_definitions":
			if seen&(1<<9) != 0 {
				return errFallback
			}
			seen |= 1 << 9
			out.ParamDefs, err = d.decodeMySQLColumnDefSlice()
		case "eofAfterParamDefs":
			if seen&(1<<10) != 0 {
				return errFallback
			}
			seen |= 1 << 10
			out.EOFAfterParamDefs, err = d.decodeByteSlice()
		case "column_definitions":
			if seen&(1<<11) != 0 {
				return errFallback
			}
			seen |= 1 << 11
			out.ColumnDefs, err = d.decodeMySQLColumnDefSlice()
		case "eofAfterColumnDefs":
			if seen&(1<<12) != 0 {
				return errFallback
			}
			seen |= 1 << 12
			out.EOFAfterColumnDefs, err = d.decodeByteSlice()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodeMySQLTextResultSet(out *mysql.TextResultSet) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "columnCount":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			out.ColumnCount, err = d.decodeUint64()
		case "columns":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			out.Columns, err = d.decodeMySQLColumnDefSlice()
		case "eofAfterColumns":
			if seen&(1<<2) != 0 {
				return errFallback
			}
			seen |= 1 << 2
			out.EOFAfterColumns, err = d.decodeByteSlice()
		case "rows":
			if seen&(1<<3) != 0 {
				return errFallback
			}
			seen |= 1 << 3
			out.Rows, err = d.decodeMySQLTextRowSlice()
		case "FinalResponse":
			if seen&(1<<4) != 0 {
				return errFallback
			}
			seen |= 1 << 4
			out.FinalResponse, err = d.decodeMySQLGenericResponse()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodeMySQLBinaryResultSet(out *mysql.BinaryProtocolResultSet) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "columnCount":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			out.ColumnCount, err = d.decodeUint64()
		case "columns":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			out.Columns, err = d.decodeMySQLColumnDefSlice()
		case "eofAfterColumns":
			if seen&(1<<2) != 0 {
				return errFallback
			}
			seen |= 1 << 2
			out.EOFAfterColumns, err = d.decodeByteSlice()
		case "rows":
			if seen&(1<<3) != 0 {
				return errFallback
			}
			seen |= 1 << 3
			out.Rows, err = d.decodeMySQLBinaryRowSlice()
		case "FinalResponse":
			if seen&(1<<4) != 0 {
				return errFallback
			}
			seen |= 1 << 4
			out.FinalResponse, err = d.decodeMySQLGenericResponse()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodeMySQLGenericResponse() (*mysql.GenericResponse, error) {
	if err := d.next(); err != nil {
		return nil, err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil, nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return nil, errFallback
	}
	out := &mysql.GenericResponse{}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return nil, err
		}
		if done {
			return out, nil
		}
		switch string(key) {
		case "data":
			if seen&(1<<0) != 0 {
				return nil, errFallback
			}
			seen |= 1 << 0
			out.Data, err = d.decodeByteSlice()
		case "type":
			if seen&(1<<1) != 0 {
				return nil, errFallback
			}
			seen |= 1 << 1
			out.Type, err = d.decodeString()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return nil, err
		}
	}
}

func (d *inPlaceDecoder) decodeMySQLColumnDefSlice() ([]*mysql.ColumnDefinition41, error) {
	if err := d.next(); err != nil {
		return nil, err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil, nil
	}
	if d.ev.Type != yamlstream.SequenceStartEvent {
		return nil, errFallback
	}
	out := []*mysql.ColumnDefinition41{}
	for {
		if err := d.next(); err != nil {
			return nil, err
		}
		if d.ev.Type == yamlstream.SequenceEndEvent {
			return out, nil
		}
		if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
			out = append(out, nil)
			continue
		}
		if d.ev.Type != yamlstream.MappingStartEvent {
			return nil, errFallback
		}
		col := &mysql.ColumnDefinition41{}
		var seen uint64
		var extra map[string]struct{}
		for {
			key, done, err := d.nextKey()
			if err != nil {
				return nil, err
			}
			if done {
				break
			}
			switch string(key) {
			case "header":
				if seen&(1<<0) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 0
				err = d.decodeMySQLHeader(&col.Header)
			case "catalog":
				if seen&(1<<1) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 1
				col.Catalog, err = d.decodeString()
			case "schema":
				if seen&(1<<2) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 2
				col.Schema, err = d.decodeString()
			case "table":
				if seen&(1<<3) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 3
				col.Table, err = d.decodeString()
			case "org_table":
				if seen&(1<<4) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 4
				col.OrgTable, err = d.decodeString()
			case "name":
				if seen&(1<<5) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 5
				col.Name, err = d.decodeString()
			case "org_name":
				if seen&(1<<6) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 6
				col.OrgName, err = d.decodeString()
			case "extended_metadata":
				if seen&(1<<7) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 7
				col.ExtendedMetadata, err = d.decodeMySQLColumnExtMetaSlice()
			case "fixed_length":
				if seen&(1<<8) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 8
				col.FixedLength, err = d.decodeUint8()
			case "character_set":
				if seen&(1<<9) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 9
				col.CharacterSet, err = d.decodeUint16()
			case "column_length":
				if seen&(1<<10) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 10
				col.ColumnLength, err = d.decodeUint32()
			case "type":
				if seen&(1<<11) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 11
				col.Type, err = d.decodeUint8()
			case "flags":
				if seen&(1<<12) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 12
				col.Flags, err = d.decodeUint16()
			case "decimals":
				if seen&(1<<13) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 13
				col.Decimals, err = d.decodeUint8()
			case "filler":
				if seen&(1<<14) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 14
				col.Filler, err = d.decodeByteSlice()
			case "defaultValue":
				if seen&(1<<15) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 15
				col.DefaultValue, err = d.decodeString()
			default:
				err = d.skipUnknownKey(key, &extra)
			}
			if err != nil {
				return nil, err
			}
		}
		out = append(out, col)
	}
}

func (d *inPlaceDecoder) decodeMySQLColumnExtMetaSlice() ([]mysql.ColumnExtendedMetadata, error) {
	if err := d.next(); err != nil {
		return nil, err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil, nil
	}
	if d.ev.Type != yamlstream.SequenceStartEvent {
		return nil, errFallback
	}
	out := []mysql.ColumnExtendedMetadata{}
	for {
		if err := d.next(); err != nil {
			return nil, err
		}
		if d.ev.Type == yamlstream.SequenceEndEvent {
			return out, nil
		}
		if isNullEvent(&d.ev) {
			return nil, errFallback
		}
		if d.ev.Type != yamlstream.MappingStartEvent {
			return nil, errFallback
		}
		var item mysql.ColumnExtendedMetadata
		var seen uint64
		var extra map[string]struct{}
		for {
			key, done, err := d.nextKey()
			if err != nil {
				return nil, err
			}
			if done {
				break
			}
			switch string(key) {
			case "kind":
				if seen&(1<<0) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 0
				item.Kind, err = d.decodeUint8()
			case "value":
				if seen&(1<<1) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 1
				item.Value, err = d.decodeString()
			default:
				err = d.skipUnknownKey(key, &extra)
			}
			if err != nil {
				return nil, err
			}
		}
		out = append(out, item)
	}
}

func (d *inPlaceDecoder) decodeMySQLTextRowSlice() ([]*mysql.TextRow, error) {
	if err := d.next(); err != nil {
		return nil, err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil, nil
	}
	if d.ev.Type != yamlstream.SequenceStartEvent {
		return nil, errFallback
	}
	out := []*mysql.TextRow{}
	for {
		if err := d.next(); err != nil {
			return nil, err
		}
		if d.ev.Type == yamlstream.SequenceEndEvent {
			return out, nil
		}
		if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
			out = append(out, nil)
			continue
		}
		if d.ev.Type != yamlstream.MappingStartEvent {
			return nil, errFallback
		}
		row := &mysql.TextRow{}
		var seen uint64
		var extra map[string]struct{}
		for {
			key, done, err := d.nextKey()
			if err != nil {
				return nil, err
			}
			if done {
				break
			}
			switch string(key) {
			case "header":
				if seen&(1<<0) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 0
				err = d.decodeMySQLHeader(&row.Header)
			case "values":
				if seen&(1<<1) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 1
				row.Values, err = d.decodeMySQLColumnEntrySlice()
			default:
				err = d.skipUnknownKey(key, &extra)
			}
			if err != nil {
				return nil, err
			}
		}
		out = append(out, row)
	}
}

func (d *inPlaceDecoder) decodeMySQLBinaryRowSlice() ([]*mysql.BinaryRow, error) {
	if err := d.next(); err != nil {
		return nil, err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil, nil
	}
	if d.ev.Type != yamlstream.SequenceStartEvent {
		return nil, errFallback
	}
	out := []*mysql.BinaryRow{}
	for {
		if err := d.next(); err != nil {
			return nil, err
		}
		if d.ev.Type == yamlstream.SequenceEndEvent {
			return out, nil
		}
		if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
			out = append(out, nil)
			continue
		}
		if d.ev.Type != yamlstream.MappingStartEvent {
			return nil, errFallback
		}
		row := &mysql.BinaryRow{}
		var seen uint64
		var extra map[string]struct{}
		for {
			key, done, err := d.nextKey()
			if err != nil {
				return nil, err
			}
			if done {
				break
			}
			switch string(key) {
			case "header":
				if seen&(1<<0) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 0
				err = d.decodeMySQLHeader(&row.Header)
			case "values":
				if seen&(1<<1) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 1
				row.Values, err = d.decodeMySQLColumnEntrySlice()
			case "okAfterRow":
				if seen&(1<<2) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 2
				row.OkAfterRow, err = d.decodeBool()
			case "rowNullBuffer":
				if seen&(1<<3) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 3
				row.RowNullBuffer, err = d.decodeByteSlice()
			default:
				err = d.skipUnknownKey(key, &extra)
			}
			if err != nil {
				return nil, err
			}
		}
		out = append(out, row)
	}
}

func (d *inPlaceDecoder) decodeMySQLColumnEntrySlice() ([]mysql.ColumnEntry, error) {
	if err := d.next(); err != nil {
		return nil, err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil, nil
	}
	if d.ev.Type != yamlstream.SequenceStartEvent {
		return nil, errFallback
	}
	out := []mysql.ColumnEntry{}
	for {
		if err := d.next(); err != nil {
			return nil, err
		}
		if d.ev.Type == yamlstream.SequenceEndEvent {
			return out, nil
		}
		if isNullEvent(&d.ev) {
			return nil, errFallback
		}
		if d.ev.Type != yamlstream.MappingStartEvent {
			return nil, errFallback
		}
		var item mysql.ColumnEntry
		var seen uint64
		var extra map[string]struct{}
		for {
			key, done, err := d.nextKey()
			if err != nil {
				return nil, err
			}
			if done {
				break
			}
			switch string(key) {
			case "type":
				if seen&(1<<0) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 0
				var b byte
				b, err = d.decodeUint8()
				item.Type = mysql.FieldType(b)
			case "name":
				if seen&(1<<1) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 1
				item.Name, err = d.decodeString()
			case "value":
				if seen&(1<<2) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 2
				item.Value, err = d.decodeAny(0)
			case "unsigned":
				if seen&(1<<3) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 3
				item.Unsigned, err = d.decodeBool()
			default:
				err = d.skipUnknownKey(key, &extra)
			}
			if err != nil {
				return nil, err
			}
		}
		out = append(out, item)
	}
}

// -- Mongo spec decoder -------------------------------------------------------

func (d *inPlaceDecoder) decodeMongoSpec(out *models.MockSpec) error {
	out.MongoRequests = []models.MongoRequest{}
	out.MongoResponses = []models.MongoResponse{}

	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "fault":
			return errFallback
		case "metadata":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			out.Metadata, err = d.decodeStringMap()
		case "requests":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			out.MongoRequests, err = d.decodeMongoRequests()
		case "responses":
			if seen&(1<<2) != 0 {
				return errFallback
			}
			seen |= 1 << 2
			out.MongoResponses, err = d.decodeMongoResponses()
		case "created":
			if seen&(1<<3) != 0 {
				return errFallback
			}
			seen |= 1 << 3
			out.Created, err = d.decodeInt64()
		case "reqTimestampMock":
			if seen&(1<<4) != 0 {
				return errFallback
			}
			seen |= 1 << 4
			out.ReqTimestampMock, err = d.decodeTime()
		case "resTimestampMock":
			if seen&(1<<5) != 0 {
				return errFallback
			}
			seen |= 1 << 5
			out.ResTimestampMock, err = d.decodeTime()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodeMongoRequests() ([]models.MongoRequest, error) {
	if err := d.next(); err != nil {
		return nil, err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return []models.MongoRequest{}, nil
	}
	if d.ev.Type != yamlstream.SequenceStartEvent {
		return nil, errFallback
	}
	out := []models.MongoRequest{}
	for {
		if err := d.next(); err != nil {
			return nil, err
		}
		if d.ev.Type == yamlstream.SequenceEndEvent {
			return out, nil
		}
		if d.ev.Type != yamlstream.MappingStartEvent {
			return nil, errFallback
		}
		var req models.MongoRequest
		var seen uint64
		var extra map[string]struct{}
		hasMessage := false
		for {
			key, done, err := d.nextKey()
			if err != nil {
				return nil, err
			}
			if done {
				break
			}
			switch string(key) {
			case "header":
				if seen&(1<<0) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 0
				req.Header, err = d.decodeMongoHeader()
			case "message":
				if seen&(1<<1) != 0 || req.Header == nil {
					return nil, errFallback
				}
				seen |= 1 << 1
				hasMessage = true
				req.Message, err = d.decodeMongoWireMessage(req.Header.Opcode)
			case "read_delay":
				if seen&(1<<2) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 2
				req.ReadDelay, err = d.decodeInt64()
			default:
				err = d.skipUnknownKey(key, &extra)
			}
			if err != nil {
				return nil, err
			}
		}
		if req.Header == nil {
			return nil, errFallback
		}
		if !hasMessage {
			req.Message = defaultMongoWireMessage(req.Header.Opcode)
		}
		out = append(out, req)
	}
}

func (d *inPlaceDecoder) decodeMongoResponses() ([]models.MongoResponse, error) {
	if err := d.next(); err != nil {
		return nil, err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return []models.MongoResponse{}, nil
	}
	if d.ev.Type != yamlstream.SequenceStartEvent {
		return nil, errFallback
	}
	out := []models.MongoResponse{}
	for {
		if err := d.next(); err != nil {
			return nil, err
		}
		if d.ev.Type == yamlstream.SequenceEndEvent {
			return out, nil
		}
		if d.ev.Type != yamlstream.MappingStartEvent {
			return nil, errFallback
		}
		var resp models.MongoResponse
		var seen uint64
		var extra map[string]struct{}
		hasMessage := false
		for {
			key, done, err := d.nextKey()
			if err != nil {
				return nil, err
			}
			if done {
				break
			}
			switch string(key) {
			case "header":
				if seen&(1<<0) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 0
				resp.Header, err = d.decodeMongoHeader()
			case "message":
				if seen&(1<<1) != 0 || resp.Header == nil {
					return nil, errFallback
				}
				seen |= 1 << 1
				hasMessage = true
				resp.Message, err = d.decodeMongoWireMessage(resp.Header.Opcode)
			case "read_delay":
				if seen&(1<<2) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 2
				resp.ReadDelay, err = d.decodeInt64()
			default:
				err = d.skipUnknownKey(key, &extra)
			}
			if err != nil {
				return nil, err
			}
		}
		if resp.Header == nil {
			return nil, errFallback
		}
		if !hasMessage {
			resp.Message = defaultMongoWireMessage(resp.Header.Opcode)
		}
		out = append(out, resp)
	}
}

func (d *inPlaceDecoder) decodeMongoHeader() (*models.MongoHeader, error) {
	if err := d.next(); err != nil {
		return nil, err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil, nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return nil, errFallback
	}
	out := &models.MongoHeader{}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return nil, err
		}
		if done {
			return out, nil
		}
		switch string(key) {
		case "length":
			if seen&(1<<0) != 0 {
				return nil, errFallback
			}
			seen |= 1 << 0
			out.Length, err = d.decodeInt32()
		case "requestId":
			if seen&(1<<1) != 0 {
				return nil, errFallback
			}
			seen |= 1 << 1
			out.RequestID, err = d.decodeInt32()
		case "responseTo":
			if seen&(1<<2) != 0 {
				return nil, errFallback
			}
			seen |= 1 << 2
			out.ResponseTo, err = d.decodeInt32()
		case "Opcode":
			if seen&(1<<3) != 0 {
				return nil, errFallback
			}
			seen |= 1 << 3
			var v int32
			v, err = d.decodeInt32()
			out.Opcode = wiremessage.OpCode(v)
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return nil, err
		}
	}
}

func defaultMongoWireMessage(opcode wiremessage.OpCode) any {
	switch opcode {
	case wiremessage.OpMsg:
		return &models.MongoOpMessage{}
	case wiremessage.OpReply:
		return &models.MongoOpReply{}
	case wiremessage.OpQuery: //nolint:staticcheck // legacy Mongo OpQuery wire decoding
		return &models.MongoOpQuery{}
	default:
		return nil
	}
}

func (d *inPlaceDecoder) decodeMongoWireMessage(opcode wiremessage.OpCode) (any, error) {
	switch opcode {
	case wiremessage.OpMsg:
		msg := &models.MongoOpMessage{}
		if err := d.decodeMongoOpMessage(msg); err != nil {
			return nil, err
		}
		return msg, nil
	case wiremessage.OpReply:
		msg := &models.MongoOpReply{}
		if err := d.decodeMongoOpReply(msg); err != nil {
			return nil, err
		}
		return msg, nil
	case wiremessage.OpQuery: //nolint:staticcheck // legacy Mongo OpQuery wire decoding
		msg := &models.MongoOpQuery{}
		if err := d.decodeMongoOpQuery(msg); err != nil {
			return nil, err
		}
		return msg, nil
	default:
		if err := d.skipValue(); err != nil {
			return nil, err
		}
		return nil, nil
	}
}

func (d *inPlaceDecoder) decodeMongoOpMessage(out *models.MongoOpMessage) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "flagBits":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			out.FlagBits, err = d.decodeInt()
		case "sections":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			out.Sections, err = d.decodeStringSlice()
		case "checksum":
			if seen&(1<<2) != 0 {
				return errFallback
			}
			seen |= 1 << 2
			out.Checksum, err = d.decodeInt()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodeMongoOpReply(out *models.MongoOpReply) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "response_flags":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			out.ResponseFlags, err = d.decodeInt32()
		case "cursor_id":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			out.CursorID, err = d.decodeInt64()
		case "starting_from":
			if seen&(1<<2) != 0 {
				return errFallback
			}
			seen |= 1 << 2
			out.StartingFrom, err = d.decodeInt32()
		case "number_returned":
			if seen&(1<<3) != 0 {
				return errFallback
			}
			seen |= 1 << 3
			out.NumberReturned, err = d.decodeInt32()
		case "documents":
			if seen&(1<<4) != 0 {
				return errFallback
			}
			seen |= 1 << 4
			out.Documents, err = d.decodeStringSlice()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodeMongoOpQuery(out *models.MongoOpQuery) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "flags":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			out.Flags, err = d.decodeInt32()
		case "collection_name":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			out.FullCollectionName, err = d.decodeString()
		case "number_to_skip":
			if seen&(1<<2) != 0 {
				return errFallback
			}
			seen |= 1 << 2
			out.NumberToSkip, err = d.decodeInt32()
		case "number_to_return":
			if seen&(1<<3) != 0 {
				return errFallback
			}
			seen |= 1 << 3
			out.NumberToReturn, err = d.decodeInt32()
		case "query":
			if seen&(1<<4) != 0 {
				return errFallback
			}
			seen |= 1 << 4
			out.Query, err = d.decodeString()
		case "return_fields_selector":
			if seen&(1<<5) != 0 {
				return errFallback
			}
			seen |= 1 << 5
			out.ReturnFieldsSelector, err = d.decodeString()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

// -- PostgresV2 spec decoder --------------------------------------------------

func (d *inPlaceDecoder) decodePostgresV2Spec(out *models.MockSpec) error {
	out.PostgresRequestsV2 = []postgres.Request{}
	out.PostgresResponsesV2 = []postgres.Response{}

	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		switch string(key) {
		case "fault":
			return errFallback
		case "metadata":
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			out.Metadata, err = d.decodeStringMap()
		case "requests":
			if seen&(1<<1) != 0 {
				return errFallback
			}
			seen |= 1 << 1
			out.PostgresRequestsV2, err = d.decodePostgresV2Requests()
		case "responses":
			if seen&(1<<2) != 0 {
				return errFallback
			}
			seen |= 1 << 2
			out.PostgresResponsesV2, err = d.decodePostgresV2Responses()
		case "created":
			if seen&(1<<3) != 0 {
				return errFallback
			}
			seen |= 1 << 3
			out.Created, err = d.decodeInt64()
		case "reqtimestampmock":
			if seen&(1<<4) != 0 {
				return errFallback
			}
			seen |= 1 << 4
			out.ReqTimestampMock, err = d.decodeTime()
		case "restimestampmock":
			if seen&(1<<5) != 0 {
				return errFallback
			}
			seen |= 1 << 5
			out.ResTimestampMock, err = d.decodeTime()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodePostgresV2Requests() ([]postgres.Request, error) {
	if err := d.next(); err != nil {
		return nil, err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return []postgres.Request{}, nil
	}
	if d.ev.Type != yamlstream.SequenceStartEvent {
		return nil, errFallback
	}
	out := []postgres.Request{}
	for {
		if err := d.next(); err != nil {
			return nil, err
		}
		if d.ev.Type == yamlstream.SequenceEndEvent {
			return out, nil
		}
		if isNullEvent(&d.ev) {
			return nil, errFallback
		}
		bundle, err := d.decodePostgresV2ItemFromCurrent()
		if err != nil {
			return nil, err
		}
		out = append(out, postgres.Request{PacketBundle: bundle})
	}
}

func (d *inPlaceDecoder) decodePostgresV2Responses() ([]postgres.Response, error) {
	if err := d.next(); err != nil {
		return nil, err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return []postgres.Response{}, nil
	}
	if d.ev.Type != yamlstream.SequenceStartEvent {
		return nil, errFallback
	}
	out := []postgres.Response{}
	for {
		if err := d.next(); err != nil {
			return nil, err
		}
		if d.ev.Type == yamlstream.SequenceEndEvent {
			return out, nil
		}
		if isNullEvent(&d.ev) {
			return nil, errFallback
		}
		bundle, err := d.decodePostgresV2ItemFromCurrent()
		if err != nil {
			return nil, err
		}
		out = append(out, postgres.Response{PacketBundle: bundle})
	}
}

func (d *inPlaceDecoder) decodePostgresV2ItemFromCurrent() (postgres.PacketBundle, error) {
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return postgres.PacketBundle{}, nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return postgres.PacketBundle{}, errFallback
	}
	var bundle postgres.PacketBundle
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return postgres.PacketBundle{}, err
		}
		if done {
			return bundle, nil
		}
		switch string(key) {
		case "meta":
			if seen&(1<<0) != 0 {
				return postgres.PacketBundle{}, errFallback
			}
			seen |= 1 << 0
			_, err = d.decodeStringMap()
		case "message":
			if seen&(1<<1) != 0 {
				return postgres.PacketBundle{}, errFallback
			}
			seen |= 1 << 1
			err = d.decodePostgresV2PacketBundle(&bundle)
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return postgres.PacketBundle{}, err
		}
	}
}

func (d *inPlaceDecoder) decodePostgresV2PacketBundle(out *postgres.PacketBundle) error {
	if err := d.next(); err != nil {
		return err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return errFallback
	}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		if string(key) == "packets" {
			if seen&(1<<0) != 0 {
				return errFallback
			}
			seen |= 1 << 0
			out.Packets, err = d.decodePostgresV2PacketSlice()
		} else {
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return err
		}
	}
}

func (d *inPlaceDecoder) decodePostgresV2PacketSlice() ([]postgres.Packet, error) {
	if err := d.next(); err != nil {
		return nil, err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil, nil
	}
	if d.ev.Type != yamlstream.SequenceStartEvent {
		return nil, errFallback
	}
	out := []postgres.Packet{}
	for {
		if err := d.next(); err != nil {
			return nil, err
		}
		if d.ev.Type == yamlstream.SequenceEndEvent {
			return out, nil
		}
		if isNullEvent(&d.ev) {
			return nil, errFallback
		}
		if d.ev.Type != yamlstream.MappingStartEvent {
			return nil, errFallback
		}
		var pkt postgres.Packet
		var seen uint64
		var extra map[string]struct{}
		for {
			key, done, err := d.nextKey()
			if err != nil {
				return nil, err
			}
			if done {
				break
			}
			switch string(key) {
			case "header":
				if seen&(1<<0) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 0
				pkt.Header, err = d.decodePostgresV2PacketInfo()
			case "message":
				if seen&(1<<1) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 1
				pkt.Message, err = d.decodeAny(0)
			case "meta":
				if seen&(1<<2) != 0 {
					return nil, errFallback
				}
				seen |= 1 << 2
				pkt.Meta, err = d.decodeStringMap()
			default:
				err = d.skipUnknownKey(key, &extra)
			}
			if err != nil {
				return nil, err
			}
		}
		out = append(out, pkt)
	}
}

func (d *inPlaceDecoder) decodePostgresV2PacketInfo() (*postgres.PacketInfo, error) {
	if err := d.next(); err != nil {
		return nil, err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil, nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return nil, errFallback
	}
	out := &postgres.PacketInfo{}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return nil, err
		}
		if done {
			return out, nil
		}
		switch string(key) {
		case "header":
			if seen&(1<<0) != 0 {
				return nil, errFallback
			}
			seen |= 1 << 0
			out.Header, err = d.decodePostgresV2Header()
		case "packet_type":
			if seen&(1<<1) != 0 {
				return nil, errFallback
			}
			seen |= 1 << 1
			out.Type, err = d.decodeString()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return nil, err
		}
	}
}

func (d *inPlaceDecoder) decodePostgresV2Header() (*postgres.Header, error) {
	if err := d.next(); err != nil {
		return nil, err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil, nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return nil, errFallback
	}
	out := &postgres.Header{}
	var seen uint64
	var extra map[string]struct{}
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return nil, err
		}
		if done {
			return out, nil
		}
		switch string(key) {
		case "payload_length":
			if seen&(1<<0) != 0 {
				return nil, errFallback
			}
			seen |= 1 << 0
			out.PayloadLength, err = d.decodeUint32()
		case "packet_id":
			if seen&(1<<1) != 0 {
				return nil, errFallback
			}
			seen |= 1 << 1
			out.PacketID, err = d.decodeString()
		default:
			err = d.skipUnknownKey(key, &extra)
		}
		if err != nil {
			return nil, err
		}
	}
}

// -- Primitive & collection decoders ------------------------------------------

func shortTagBytes(tag []byte) []byte {
	if len(tag) == 0 || (len(tag) == 1 && tag[0] == '!') {
		return nil
	}
	if bytes.HasPrefix(tag, yamlLongTagPrefixBytes) {
		rest := tag[len(yamlLongTagPrefixBytes):]
		switch string(rest) {
		case "null":
			return tagNull
		case "str":
			return tagStr
		case "int":
			return tagInt
		case "float":
			return tagFloat
		case "bool":
			return tagBool
		case "timestamp":
			return tagTimestamp
		case "binary":
			return tagBinary
		case "map":
			return tagMap
		case "seq":
			return tagSeq
		case "merge":
			return tagMerge
		}
	}
	return tag
}

func isNullBytes(v []byte) bool {
	switch len(v) {
	case 0:
		return true
	case 1:
		return v[0] == '~'
	case 4:
		s := string(v)
		return s == "null" || s == "Null" || s == "NULL"
	default:
		return false
	}
}

func isNullEvent(ev *yamlstream.RawEvent) bool {
	if ev.Type != yamlstream.ScalarEvent {
		return false
	}
	if tag := shortTagBytes(ev.Tag); len(tag) > 0 {
		return bytes.Equal(tag, tagNull) && isNullBytes(ev.Value)
	}
	return ev.ScalarStyle == yamlstream.PlainScalarStyle && isNullBytes(ev.Value)
}

// decodeStrictBase64Bytes matches gopkg.in/yaml.v3's !!binary decoding, which
// uses base64.StdEncoding.Decode directly (ignoring '\r'/'\n' only, not spaces
// or tabs).
func decodeStrictBase64Bytes(raw []byte) ([]byte, error) {
	dst := make([]byte, base64.StdEncoding.DecodedLen(len(raw)))
	n, err := base64.StdEncoding.Decode(dst, raw)
	if err != nil {
		return nil, errFallback
	}
	return dst[:n], nil
}

func decodeBase64Bytes(raw []byte) ([]byte, error) {
	// Strip ASCII whitespace (YAML !!binary scalars wrap lines with '\n' / spaces).
	hasSpace := false
	for _, b := range raw {
		if b == ' ' || b == '\n' || b == '\r' || b == '\t' {
			hasSpace = true
			break
		}
	}
	src := raw
	if hasSpace {
		buf := make([]byte, 0, len(raw))
		for _, b := range raw {
			if b != ' ' && b != '\n' && b != '\r' && b != '\t' {
				buf = append(buf, b)
			}
		}
		src = buf
	}
	dst := make([]byte, base64.StdEncoding.DecodedLen(len(src)))
	n, err := base64.StdEncoding.Decode(dst, src)
	if err != nil {
		return nil, errFallback
	}
	return dst[:n], nil
}

func (d *inPlaceDecoder) decodeString() (string, error) {
	if err := d.next(); err != nil {
		return "", err
	}
	return d.decodeStringFromCurrent()
}

func (d *inPlaceDecoder) decodeStringFromCurrent() (string, error) {
	if d.ev.Type != yamlstream.ScalarEvent {
		return "", errFallback
	}
	if isNullEvent(&d.ev) {
		return "", nil
	}
	tag := shortTagBytes(d.ev.Tag)
	if bytes.Equal(tag, tagBinary) {
		decoded, err := decodeStrictBase64Bytes(d.ev.Value)
		if err != nil {
			return "", err
		}
		return string(decoded), nil
	}
	if len(tag) > 0 && !bytes.Equal(tag, tagStr) {
		return "", errFallback
	}
	return string(d.ev.Value), nil
}

func (d *inPlaceDecoder) decodeBinaryBytes() (models.BinaryBytes, error) {
	if err := d.next(); err != nil {
		return nil, err
	}
	switch d.ev.Type {
	case yamlstream.ScalarEvent:
		tag := shortTagBytes(d.ev.Tag)
		if bytes.Equal(tag, tagNull) {
			if !isNullBytes(d.ev.Value) {
				return nil, errFallback
			}
			return nil, nil
		}
		if len(tag) > 0 && !bytes.Equal(tag, tagStr) && !bytes.Equal(tag, tagBinary) {
			return nil, errFallback
		}
		if isNullEvent(&d.ev) || len(d.ev.Value) == 0 {
			return nil, nil
		}
		decoded, err := decodeBase64Bytes(d.ev.Value)
		if err != nil {
			return nil, err
		}
		return models.BinaryBytes(decoded), nil
	case yamlstream.SequenceStartEvent:
		raw, err := d.decodeByteSliceFromCurrent()
		if err != nil {
			return nil, err
		}
		return models.BinaryBytes(raw), nil
	default:
		return nil, errFallback
	}
}

// parseDecimalInt64 parses a strict base-10 signed integer without allocations.
// Leading zeros (other than single "0", "+0", "-0"), underscores, hex/octal/
// binary prefixes, and overflows return ok=false so the caller falls back.
func parseDecimalInt64(b []byte) (int64, bool) {
	if len(b) == 0 {
		return 0, false
	}
	neg := false
	i := 0
	switch b[0] {
	case '-':
		neg = true
		i = 1
	case '+':
		i = 1
	}
	if i >= len(b) {
		return 0, false
	}
	if b[i] == '0' && i+1 < len(b) {
		return 0, false // octal / hex / binary / leading-zero form
	}
	const maxUint64Cutoff = uint64(1) << 63
	var u uint64
	for ; i < len(b); i++ {
		c := b[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		d := uint64(c - '0')
		if u > (math.MaxUint64-d)/10 {
			return 0, false
		}
		u = u*10 + d
	}
	if neg {
		if u > maxUint64Cutoff {
			return 0, false
		}
		if u == maxUint64Cutoff {
			return math.MinInt64, true
		}
		return -int64(u), true
	}
	if u > math.MaxInt64 {
		return 0, false
	}
	return int64(u), true
}

func parseDecimalUint64(b []byte) (uint64, bool) {
	if len(b) == 0 {
		return 0, false
	}
	i := 0
	if b[0] == '+' {
		i = 1
	}
	if i >= len(b) {
		return 0, false
	}
	if b[i] == '0' && i+1 < len(b) {
		return 0, false
	}
	var u uint64
	for ; i < len(b); i++ {
		c := b[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		d := uint64(c - '0')
		if u > (math.MaxUint64-d)/10 {
			return 0, false
		}
		u = u*10 + d
	}
	if b[0] == '+' && u > math.MaxInt64 {
		return 0, false
	}
	return u, true
}

func (d *inPlaceDecoder) decodeInt64() (int64, error) {
	if err := d.next(); err != nil {
		return 0, err
	}
	return d.decodeInt64FromCurrent()
}

func (d *inPlaceDecoder) decodeInt64FromCurrent() (int64, error) {
	if d.ev.Type != yamlstream.ScalarEvent {
		return 0, errFallback
	}
	if isNullEvent(&d.ev) {
		return 0, nil
	}
	tag := shortTagBytes(d.ev.Tag)
	if d.ev.ScalarStyle != yamlstream.PlainScalarStyle && !bytes.Equal(tag, tagInt) {
		return 0, errFallback
	}
	if len(tag) > 0 && !bytes.Equal(tag, tagInt) {
		return 0, errFallback
	}
	v, ok := parseDecimalInt64(d.ev.Value)
	if !ok {
		return 0, errFallback
	}
	return v, nil
}

func (d *inPlaceDecoder) decodeInt() (int, error) {
	v, err := d.decodeInt64()
	if err != nil {
		return 0, err
	}
	if int64(int(v)) != v {
		return 0, errFallback
	}
	return int(v), nil
}

func (d *inPlaceDecoder) decodeInt32() (int32, error) {
	v, err := d.decodeInt64()
	if err != nil {
		return 0, err
	}
	if v < math.MinInt32 || v > math.MaxInt32 {
		return 0, errFallback
	}
	return int32(v), nil
}

func (d *inPlaceDecoder) decodeUint64() (uint64, error) {
	if err := d.next(); err != nil {
		return 0, err
	}
	return d.decodeUint64FromCurrent()
}

func (d *inPlaceDecoder) decodeUint64FromCurrent() (uint64, error) {
	if d.ev.Type != yamlstream.ScalarEvent {
		return 0, errFallback
	}
	if isNullEvent(&d.ev) {
		return 0, nil
	}
	tag := shortTagBytes(d.ev.Tag)
	if d.ev.ScalarStyle != yamlstream.PlainScalarStyle && !bytes.Equal(tag, tagInt) {
		return 0, errFallback
	}
	if len(tag) > 0 && !bytes.Equal(tag, tagInt) {
		return 0, errFallback
	}
	v, ok := parseDecimalUint64(d.ev.Value)
	if !ok {
		return 0, errFallback
	}
	return v, nil
}

func (d *inPlaceDecoder) decodeUint() (uint, error) {
	v, err := d.decodeUint64()
	if err != nil {
		return 0, err
	}
	if uint64(uint(v)) != v {
		return 0, errFallback
	}
	return uint(v), nil
}

func (d *inPlaceDecoder) decodeUint32() (uint32, error) {
	v, err := d.decodeUint64()
	if err != nil {
		return 0, err
	}
	if v > math.MaxUint32 {
		return 0, errFallback
	}
	return uint32(v), nil
}

func (d *inPlaceDecoder) decodeUint16() (uint16, error) {
	v, err := d.decodeUint64()
	if err != nil {
		return 0, err
	}
	if v > math.MaxUint16 {
		return 0, errFallback
	}
	return uint16(v), nil
}

func (d *inPlaceDecoder) decodeUint8() (uint8, error) {
	if err := d.next(); err != nil {
		return 0, err
	}
	return d.decodeUint8FromCurrent()
}

func (d *inPlaceDecoder) decodeUint8FromCurrent() (uint8, error) {
	v, err := d.decodeUint64FromCurrent()
	if err != nil {
		return 0, err
	}
	if v > math.MaxUint8 {
		return 0, errFallback
	}
	return uint8(v), nil
}

func (d *inPlaceDecoder) decodeBool() (bool, error) {
	if err := d.next(); err != nil {
		return false, err
	}
	if d.ev.Type != yamlstream.ScalarEvent {
		return false, errFallback
	}
	if isNullEvent(&d.ev) {
		return false, nil
	}
	tag := shortTagBytes(d.ev.Tag)
	if d.ev.ScalarStyle != yamlstream.PlainScalarStyle && !bytes.Equal(tag, tagBool) {
		return false, errFallback
	}
	if len(tag) > 0 && !bytes.Equal(tag, tagBool) {
		return false, errFallback
	}
	switch string(d.ev.Value) {
	case "true", "True", "TRUE":
		return true, nil
	case "false", "False", "FALSE":
		return false, nil
	default:
		return false, errFallback
	}
}

func (d *inPlaceDecoder) decodeTime() (time.Time, error) {
	if err := d.next(); err != nil {
		return time.Time{}, err
	}
	if d.ev.Type != yamlstream.ScalarEvent {
		return time.Time{}, errFallback
	}
	if isNullEvent(&d.ev) {
		return time.Time{}, nil
	}
	tag := shortTagBytes(d.ev.Tag)
	if len(tag) > 0 && !bytes.Equal(tag, tagTimestamp) && !bytes.Equal(tag, tagStr) {
		return time.Time{}, errFallback
	}
	if (d.ev.ScalarStyle != yamlstream.PlainScalarStyle || bytes.Equal(tag, tagStr)) && len(d.ev.Value) > 10 && d.ev.Value[10] == 't' {
		return time.Time{}, errFallback
	}
	t, err := parseRFC3339NanoBytes(d.ev.Value)
	if err != nil {
		return time.Time{}, errFallback
	}
	return t, nil
}

// parseRFC3339NanoBytes parses an RFC3339 / RFC3339Nano timestamp directly
// from UTF-8 bytes without allocating a string for the common Z / +/-HH:MM forms.
func parseRFC3339NanoBytes(b []byte) (time.Time, error) {
	// Minimum valid RFC3339 is "2006-01-02T15:04:05Z" (20 bytes).
	if len(b) < 20 {
		return time.Time{}, errFallback
	}
	if b[4] != '-' || b[7] != '-' || (b[10] != 'T' && b[10] != 't') || b[13] != ':' || b[16] != ':' {
		return time.Time{}, errFallback
	}
	year, ok := parse4Digits(b[0:4])
	if !ok {
		return time.Time{}, errFallback
	}
	month, ok := parse2Digits(b[5:7])
	if !ok || month < 1 || month > 12 {
		return time.Time{}, errFallback
	}
	day, ok := parse2Digits(b[8:10])
	if !ok || day < 1 || day > 31 {
		return time.Time{}, errFallback
	}
	hour, ok := parse2Digits(b[11:13])
	if !ok || hour > 23 {
		return time.Time{}, errFallback
	}
	min, ok := parse2Digits(b[14:16])
	if !ok || min > 59 {
		return time.Time{}, errFallback
	}
	sec, ok := parse2Digits(b[17:19])
	if !ok || sec > 59 {
		return time.Time{}, errFallback
	}
	pos := 19
	nsec := 0
	if pos < len(b) && b[pos] == '.' {
		pos++
		start := pos
		scale := 100000000
		for pos < len(b) && b[pos] >= '0' && b[pos] <= '9' {
			if scale > 0 {
				nsec += int(b[pos]-'0') * scale
				scale /= 10
			}
			pos++
		}
		if pos == start || pos-start > 9 {
			return time.Time{}, errFallback
		}
	}
	if pos == len(b)-1 && b[pos] == 'Z' {
		t := time.Date(year, time.Month(month), day, hour, min, sec, nsec, time.UTC)
		// Reject out-of-range calendar dates (e.g. Feb 30) that time.Date normalizes.
		if int(t.Month()) != month || t.Day() != day {
			return time.Time{}, errFallback
		}
		return t, nil
	}
	if pos+6 == len(b) && (b[pos] == '+' || b[pos] == '-') && b[pos+3] == ':' {
		// Delegate numeric offsets (+/-HH:MM) to time.Parse so time.Local vs
		// FixedZone location assignment matches yaml.v3 / stdlib identically.
		return time.Parse(time.RFC3339Nano, string(b))
	}
	return time.Time{}, errFallback
}

func parse2Digits(b []byte) (int, bool) {
	if b[0] < '0' || b[0] > '9' || b[1] < '0' || b[1] > '9' {
		return 0, false
	}
	return int(b[0]-'0')*10 + int(b[1]-'0'), true
}

func parse4Digits(b []byte) (int, bool) {
	hi, ok1 := parse2Digits(b[0:2])
	lo, ok2 := parse2Digits(b[2:4])
	if !ok1 || !ok2 {
		return 0, false
	}
	return hi*100 + lo, true
}

func (d *inPlaceDecoder) decodeStringMap() (map[string]string, error) {
	if err := d.next(); err != nil {
		return nil, err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil, nil
	}
	if d.ev.Type != yamlstream.MappingStartEvent {
		return nil, errFallback
	}
	m := make(map[string]string)
	for {
		key, done, err := d.nextKey()
		if err != nil {
			return nil, err
		}
		if done {
			return m, nil
		}
		k := string(key)
		if _, dup := m[k]; dup {
			return nil, errFallback
		}
		v, err := d.decodeString()
		if err != nil {
			return nil, err
		}
		m[k] = v
	}
}

func (d *inPlaceDecoder) decodeStringSlice() ([]string, error) {
	if err := d.next(); err != nil {
		return nil, err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil, nil
	}
	if d.ev.Type != yamlstream.SequenceStartEvent {
		return nil, errFallback
	}
	return d.decodeStringSliceFromCurrent()
}

func (d *inPlaceDecoder) decodeStringSliceFromCurrent() ([]string, error) {
	out := []string{}
	for {
		if err := d.next(); err != nil {
			return nil, err
		}
		if d.ev.Type == yamlstream.SequenceEndEvent {
			return out, nil
		}
		if isNullEvent(&d.ev) {
			return nil, errFallback
		}
		s, err := d.decodeStringFromCurrent()
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
}

func (d *inPlaceDecoder) decodeIntSlice() ([]int, error) {
	if err := d.next(); err != nil {
		return nil, err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil, nil
	}
	if d.ev.Type != yamlstream.SequenceStartEvent {
		return nil, errFallback
	}
	out := []int{}
	for {
		if err := d.next(); err != nil {
			return nil, err
		}
		if d.ev.Type == yamlstream.SequenceEndEvent {
			return out, nil
		}
		if isNullEvent(&d.ev) {
			return nil, errFallback
		}
		v, err := d.decodeInt64FromCurrent()
		if err != nil || int64(int(v)) != v {
			return nil, errFallback
		}
		out = append(out, int(v))
	}
}

func (d *inPlaceDecoder) decodeByteSlice() ([]byte, error) {
	if err := d.next(); err != nil {
		return nil, err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return nil, nil
	}
	if d.ev.Type != yamlstream.SequenceStartEvent {
		return nil, errFallback
	}
	return d.decodeByteSliceFromCurrent()
}

func (d *inPlaceDecoder) decodeByteSliceFromCurrent() ([]byte, error) {
	out := []byte{}
	for {
		if err := d.next(); err != nil {
			return nil, err
		}
		if d.ev.Type == yamlstream.SequenceEndEvent {
			return out, nil
		}
		if isNullEvent(&d.ev) {
			return nil, errFallback
		}
		b, err := d.decodeUint8FromCurrent()
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
}

func (d *inPlaceDecoder) decodeByteArray23() ([23]byte, error) {
	var out [23]byte
	if err := d.next(); err != nil {
		return out, err
	}
	if d.ev.Type == yamlstream.ScalarEvent && isNullEvent(&d.ev) {
		return out, nil
	}
	if d.ev.Type != yamlstream.SequenceStartEvent {
		return out, errFallback
	}
	i := 0
	for {
		if err := d.next(); err != nil {
			return out, err
		}
		if d.ev.Type == yamlstream.SequenceEndEvent {
			if i != len(out) {
				return out, errFallback
			}
			return out, nil
		}
		if isNullEvent(&d.ev) {
			return out, errFallback
		}
		if i >= len(out) {
			return out, errFallback
		}
		b, err := d.decodeUint8FromCurrent()
		if err != nil {
			return out, err
		}
		out[i] = b
		i++
	}
}

func (d *inPlaceDecoder) decodeAny(depth int) (any, error) {
	if err := d.next(); err != nil {
		return nil, err
	}
	return d.decodeAnyFromCurrent(depth)
}

func (d *inPlaceDecoder) decodeAnyFromCurrent(depth int) (any, error) {
	if depth > maxInPlaceNesting {
		return nil, errFallback
	}
	switch d.ev.Type {
	case yamlstream.ScalarEvent:
		tag := shortTagBytes(d.ev.Tag)
		if d.ev.ScalarStyle != yamlstream.PlainScalarStyle {
			if len(tag) == 0 || bytes.Equal(tag, tagStr) {
				return string(d.ev.Value), nil
			}
			if bytes.Equal(tag, tagBinary) {
				decoded, err := decodeStrictBase64Bytes(d.ev.Value)
				if err != nil {
					return nil, err
				}
				return string(decoded), nil
			}
			return nil, errFallback
		}
		if len(tag) > 0 {
			switch string(tag) {
			case "!!str":
				return string(d.ev.Value), nil
			case "!!null":
				if !isNullBytes(d.ev.Value) {
					return nil, errFallback
				}
				return nil, nil
			case "!!bool":
				switch string(d.ev.Value) {
				case "true", "True", "TRUE":
					return true, nil
				case "false", "False", "FALSE":
					return false, nil
				default:
					return nil, errFallback
				}
			case "!!int":
				if iv, ok := parseDecimalInt64(d.ev.Value); ok {
					if int64(int(iv)) == iv {
						return int(iv), nil
					}
					return iv, nil
				}
				if uv, ok := parseDecimalUint64(d.ev.Value); ok {
					return uv, nil
				}
				return nil, errFallback
			case "!!float":
				// Fall back so YAML-specific float syntax (underscores, hex,
				// signed inf/nan, etc.) matches gopkg.in/yaml.v3 exactly.
				return nil, errFallback
			case "!!binary":
				decoded, err := decodeStrictBase64Bytes(d.ev.Value)
				if err != nil {
					return nil, err
				}
				return string(decoded), nil
			case "!!timestamp":
				t, ok := parseYAMLTimestampBytes(d.ev.Value)
				if !ok {
					return nil, errFallback
				}
				return t, nil
			default:
				return nil, errFallback
			}
		}
		return resolvePlainAny(d.ev.Value)
	case yamlstream.SequenceStartEvent:
		out := []any{}
		for {
			if err := d.next(); err != nil {
				return nil, err
			}
			if d.ev.Type == yamlstream.SequenceEndEvent {
				return out, nil
			}
			elem, err := d.decodeAnyFromCurrent(depth + 1)
			if err != nil {
				return nil, err
			}
			out = append(out, elem)
		}
	case yamlstream.MappingStartEvent:
		out := make(map[string]any)
		for {
			key, done, err := d.nextKey()
			if err != nil {
				return nil, err
			}
			if done {
				return out, nil
			}
			if d.ev.ScalarStyle == yamlstream.PlainScalarStyle && len(shortTagBytes(d.ev.Tag)) == 0 {
				resolved, err := resolvePlainAny(key)
				if err != nil {
					return nil, errFallback
				}
				if _, ok := resolved.(string); !ok {
					return nil, errFallback
				}
			}
			k := string(key)
			if _, dup := out[k]; dup {
				return nil, errFallback
			}
			v, err := d.decodeAny(depth + 1)
			if err != nil {
				return nil, err
			}
			out[k] = v
		}
	default:
		return nil, errFallback
	}
}

// resolvePlainAny mirrors gopkg.in/yaml.v3's YAML 1.2 plain-scalar resolution
// into Go interface{}: nil, bool, int/uint64, float64, time.Time, or string.
// Ambiguous/exotic YAML forms (.inf/.nan, octal/hex/binary, underscores)
// return errFallback so yaml.v3 resolves them verbatim.
func resolvePlainAny(v []byte) (any, error) {
	if isNullBytes(v) {
		return nil, nil
	}
	switch string(v) {
	case "true", "True", "TRUE":
		return true, nil
	case "false", "False", "FALSE":
		return false, nil
	}
	c0 := v[0]
	if c0 == '.' {
		return nil, errFallback
	}
	if (c0 >= '0' && c0 <= '9') || c0 == '+' || c0 == '-' {
		// Signed .inf / .nan forms (e.g. "+.inf", "-.Inf", "+.nan") are YAML
		// floats that strconv.ParseFloat rejects; let yaml.v3 resolve them.
		if (c0 == '+' || c0 == '-') && len(v) > 2 && v[1] == '.' && (v[2] < '0' || v[2] > '9') {
			return nil, errFallback
		}
		// Potential YAML timestamp (YYYY-...). Match gopkg.in/yaml.v3's
		// allowedTimestampFormats (RFC3339Nano, lowercase t, space-separated
		// datetime, and date-only YYYY-MM-DD). A DDDD-... plain scalar that
		// matches none of those cannot be an int or float, so yaml.v3 resolves
		// it as a string.
		if len(v) >= 5 && v[4] == '-' &&
			v[0] >= '0' && v[0] <= '9' &&
			v[1] >= '0' && v[1] <= '9' &&
			v[2] >= '0' && v[2] <= '9' &&
			v[3] >= '0' && v[3] <= '9' {
			if t, ok := parseYAMLTimestampBytes(v); ok {
				return t, nil
			}
			return string(v), nil
		}
		// Reject underscores/colons/leading-zero octal/hex/bin forms to yaml.v3.
		hasDotOrExp := false
		for _, b := range v {
			if b == '_' || b == ':' {
				return nil, errFallback
			}
			if b == '.' || b == 'e' || b == 'E' {
				hasDotOrExp = true
			}
		}
		if (c0 == '0' && len(v) > 1 && v[1] != '.' && v[1] != 'e' && v[1] != 'E') ||
			((c0 == '+' || c0 == '-') && len(v) > 2 && v[1] == '0' && v[2] != '.' && v[2] != 'e' && v[2] != 'E') {
			return nil, errFallback
		}
		if !hasDotOrExp {
			if iv, ok := parseDecimalInt64(v); ok {
				if int64(int(iv)) == iv {
					return int(iv), nil
				}
				return iv, nil
			}
			if uv, ok := parseDecimalUint64(v); ok {
				return uv, nil
			}
			// Could be a non-numeric string starting with '+'/'-' or digit (e.g. "123abc" or "-foo"),
			// or integer > MaxUint64. Only fall back if all bytes are numeric.
			allDigits := true
			start := 0
			if c0 == '+' || c0 == '-' {
				start = 1
			}
			if start >= len(v) {
				allDigits = false
			}
			for i := start; i < len(v); i++ {
				if v[i] < '0' || v[i] > '9' {
					allDigits = false
					break
				}
			}
			if allDigits {
				return nil, errFallback
			}
			return string(v), nil
		}
		if f, err := strconv.ParseFloat(string(v), 64); err == nil {
			if math.IsNaN(f) || math.IsInf(f, 0) {
				return nil, errFallback
			}
			return f, nil
		}
	}
	return string(v), nil
}

// yamlTimestampFormats mirrors gopkg.in/yaml.v3's allowedTimestampFormats.
var yamlTimestampFormats = [...]string{
	"2006-1-2T15:4:5.999999999Z07:00",
	"2006-1-2t15:4:5.999999999Z07:00",
	"2006-1-2 15:4:5.999999999",
	"2006-1-2",
}

// parseYAMLTimestampBytes parses a YAML 1.2 plain/tagged timestamp identically
// to gopkg.in/yaml.v3's parseTimestamp, with zero-allocation fast paths for
// standard YYYY-MM-DD, YYYY-MM-DD HH:MM:SS, and RFC3339Nano forms.
func parseYAMLTimestampBytes(v []byte) (time.Time, bool) {
	if len(v) < 5 || v[4] != '-' ||
		v[0] < '0' || v[0] > '9' ||
		v[1] < '0' || v[1] > '9' ||
		v[2] < '0' || v[2] > '9' ||
		v[3] < '0' || v[3] > '9' {
		return time.Time{}, false
	}
	if len(v) == 10 && v[7] == '-' {
		if t, ok := parsePlainDateBytes(v); ok {
			return t, true
		}
		return time.Time{}, false
	}
	if len(v) == 19 && v[7] == '-' && v[10] == ' ' && v[13] == ':' && v[16] == ':' {
		if t, ok := parsePlainSpaceDateTimeBytes(v); ok {
			return t, true
		}
		return time.Time{}, false
	}
	if len(v) >= 20 && v[10] == 'T' {
		if t, err := parseRFC3339NanoBytes(v); err == nil {
			return t, true
		}
	}
	s := string(v)
	for _, layout := range yamlTimestampFormats {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func parsePlainDateBytes(v []byte) (time.Time, bool) {
	y, ok1 := parseDigits(v[0:4])
	m, ok2 := parseDigits(v[5:7])
	d, ok3 := parseDigits(v[8:10])
	if !ok1 || !ok2 || !ok3 || m < 1 || m > 12 || d < 1 || d > daysInMonth(y, m) {
		return time.Time{}, false
	}
	return time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC), true
}

func parsePlainSpaceDateTimeBytes(v []byte) (time.Time, bool) {
	y, ok1 := parseDigits(v[0:4])
	m, ok2 := parseDigits(v[5:7])
	d, ok3 := parseDigits(v[8:10])
	hh, ok4 := parseDigits(v[11:13])
	mm, ok5 := parseDigits(v[14:16])
	ss, ok6 := parseDigits(v[17:19])
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 ||
		m < 1 || m > 12 || d < 1 || d > daysInMonth(y, m) ||
		hh > 23 || mm > 59 || ss > 59 {
		return time.Time{}, false
	}
	return time.Date(y, time.Month(m), d, hh, mm, ss, 0, time.UTC), true
}

func parseDigits(b []byte) (int, bool) {
	n := 0
	for _, c := range b {
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int(c-'0')
	}
	return n, true
}

func daysInMonth(year, month int) int {
	switch month {
	case 1, 3, 5, 7, 8, 10, 12:
		return 31
	case 4, 6, 9, 11:
		return 30
	case 2:
		if (year%4 == 0 && year%100 != 0) || year%400 == 0 {
			return 29
		}
		return 28
	default:
		return 0
	}
}
