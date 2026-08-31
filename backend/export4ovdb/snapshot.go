package export4ovdb

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const SneatAppFirestoreSpaceSnapshotFormat = "sneat.app-firestore-space.v1"

const firestoreTypeKey = "$firestoreType"

// Document is a lossless, recursive representation of one Firestore document.
// Missing parent documents can own Collections while Exists is false.
type Document struct {
	Exists      bool
	Fields      map[string]any
	Collections map[string]map[string]Document
}

type TimestampValue struct{ Value time.Time }
type BytesValue struct{ Value []byte }
type ReferenceValue struct{ Path string }
type GeoPointValue struct {
	Latitude  float64
	Longitude float64
}
type Vector32Value struct{ Value []float32 }
type Vector64Value struct{ Value []float64 }

// BuildCompleteSpaceSnapshot encodes a complete Space as the profile's one
// canonical data file. Firestore collection, document, and field IDs remain map
// keys and therefore can never influence the managed repository path.
func BuildCompleteSpaceSnapshot(spaceID string, root Document, createdAt time.Time) (Snapshot, error) {
	if err := validateSpaceID(spaceID); err != nil {
		return Snapshot{}, err
	}
	if createdAt.IsZero() {
		return Snapshot{}, errors.New("snapshot creation time is required")
	}
	if !root.Exists {
		return Snapshot{}, errors.New("root Space document does not exist")
	}
	document, err := documentNode(root)
	if err != nil {
		return Snapshot{}, err
	}
	rootNode := mappingNode(
		"snapshotFormat", stringNode(SneatAppFirestoreSpaceSnapshotFormat),
		"spaceId", stringNode(spaceID),
		"document", document,
	)
	var out bytes.Buffer
	encoder := yaml.NewEncoder(&out)
	encoder.SetIndent(2)
	if err = encoder.Encode(rootNode); err != nil {
		return Snapshot{}, fmt.Errorf("encode canonical Space snapshot: %w", err)
	}
	if err = encoder.Close(); err != nil {
		return Snapshot{}, fmt.Errorf("close canonical Space snapshot encoder: %w", err)
	}
	snapshot := Snapshot{
		SpaceID:        spaceID,
		SchemaIdentity: SneatAppSpaceExportProfile,
		CreatedAt:      createdAt.UTC(),
		Files: []File{{
			Path:    managedSpaceFilePath(spaceID),
			Content: out.Bytes(),
		}},
	}
	snapshot.SourceRevision = DeterministicSourceRevision(snapshot)
	if err = snapshot.Validate(); err != nil {
		return Snapshot{}, err
	}
	return snapshot, nil
}

func documentNode(document Document) (*yaml.Node, error) {
	fields, err := stringMapNode(document.Fields)
	if err != nil {
		return nil, fmt.Errorf("encode document fields: %w", err)
	}
	collectionIDs := sortedKeys(document.Collections)
	collections := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	if len(collectionIDs) == 0 {
		collections.Style = yaml.FlowStyle
	}
	for _, collectionID := range collectionIDs {
		documents := document.Collections[collectionID]
		documentIDs := sortedKeys(documents)
		documentMap := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		if len(documentIDs) == 0 {
			documentMap.Style = yaml.FlowStyle
		}
		for _, documentID := range documentIDs {
			child, childErr := documentNode(documents[documentID])
			if childErr != nil {
				return nil, fmt.Errorf("encode collection %q document %q: %w", collectionID, documentID, childErr)
			}
			documentMap.Content = append(documentMap.Content, stringNode(documentID), child)
		}
		collections.Content = append(collections.Content, stringNode(collectionID), documentMap)
	}
	return mappingNode(
		"exists", boolNode(document.Exists),
		"fields", fields,
		"collections", collections,
	), nil
}

func stringMapNode(values map[string]any) (*yaml.Node, error) {
	node := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	keys := sortedKeys(values)
	if len(keys) == 0 {
		node.Style = yaml.FlowStyle
	}
	for _, key := range keys {
		value, err := valueNode(values[key])
		if err != nil {
			return nil, fmt.Errorf("field %q: %w", key, err)
		}
		node.Content = append(node.Content, stringNode(key), value)
	}
	return node, nil
}

func valueNode(value any) (*yaml.Node, error) {
	switch value := value.(type) {
	case nil:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null", Value: "null"}, nil
	case bool:
		return boolNode(value), nil
	case string:
		return stringNode(value), nil
	case int:
		return intNode(strconv.FormatInt(int64(value), 10)), nil
	case int8:
		return intNode(strconv.FormatInt(int64(value), 10)), nil
	case int16:
		return intNode(strconv.FormatInt(int64(value), 10)), nil
	case int32:
		return intNode(strconv.FormatInt(int64(value), 10)), nil
	case int64:
		return intNode(strconv.FormatInt(value, 10)), nil
	case uint:
		return intNode(strconv.FormatUint(uint64(value), 10)), nil
	case uint8:
		return intNode(strconv.FormatUint(uint64(value), 10)), nil
	case uint16:
		return intNode(strconv.FormatUint(uint64(value), 10)), nil
	case uint32:
		return intNode(strconv.FormatUint(uint64(value), 10)), nil
	case uint64:
		return intNode(strconv.FormatUint(value, 10)), nil
	case float32:
		return floatNode(float64(value), 32), nil
	case float64:
		return floatNode(value, 64), nil
	case []any:
		return sequenceNode(value)
	case map[string]any:
		if _, reserved := value[firestoreTypeKey]; reserved {
			return nil, fmt.Errorf("map uses reserved key %q", firestoreTypeKey)
		}
		return stringMapNode(value)
	case TimestampValue:
		if value.Value.IsZero() {
			return nil, errors.New("timestamp value is required")
		}
		return specialValueNode("timestamp", "value", stringNode(value.Value.UTC().Format(time.RFC3339Nano))), nil
	case BytesValue:
		return specialValueNode("bytes", "value", stringNode(base64.StdEncoding.EncodeToString(value.Value))), nil
	case ReferenceValue:
		if err := validateReferencePath(value.Path); err != nil {
			return nil, err
		}
		return specialValueNode("reference", "path", stringNode(value.Path)), nil
	case GeoPointValue:
		if !isFinite(value.Latitude) || !isFinite(value.Longitude) {
			return nil, errors.New("geoPoint coordinates must be finite")
		}
		return mappingNode(
			firestoreTypeKey, stringNode("geoPoint"),
			"latitude", floatNode(value.Latitude, 64),
			"longitude", floatNode(value.Longitude, 64),
		), nil
	case Vector32Value:
		items := make([]any, len(value.Value))
		for i, item := range value.Value {
			items[i] = item
		}
		sequence, err := sequenceNode(items)
		if err != nil {
			return nil, err
		}
		return specialValueNode("vector32", "value", sequence), nil
	case Vector64Value:
		items := make([]any, len(value.Value))
		for i, item := range value.Value {
			items[i] = item
		}
		sequence, err := sequenceNode(items)
		if err != nil {
			return nil, err
		}
		return specialValueNode("vector64", "value", sequence), nil
	default:
		return nil, fmt.Errorf("unsupported Firestore value type %T", value)
	}
}

func sequenceNode(values []any) (*yaml.Node, error) {
	node := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
	if len(values) == 0 {
		node.Style = yaml.FlowStyle
	}
	for i, value := range values {
		item, err := valueNode(value)
		if err != nil {
			return nil, fmt.Errorf("array index %d: %w", i, err)
		}
		node.Content = append(node.Content, item)
	}
	return node, nil
}

func specialValueNode(firestoreType, valueKey string, value *yaml.Node) *yaml.Node {
	return mappingNode(firestoreTypeKey, stringNode(firestoreType), valueKey, value)
}

func mappingNode(keyValues ...any) *yaml.Node {
	node := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	for i := 0; i < len(keyValues); i += 2 {
		node.Content = append(node.Content, stringNode(keyValues[i].(string)), keyValues[i+1].(*yaml.Node))
	}
	return node
}

func stringNode(value string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value}
}

func boolNode(value bool) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: strconv.FormatBool(value)}
}

func intNode(value string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: value}
}

func floatNode(value float64, bits int) *yaml.Node {
	formatted := strconv.FormatFloat(value, 'g', -1, bits)
	switch {
	case math.IsNaN(value):
		formatted = ".nan"
	case math.IsInf(value, 1):
		formatted = ".inf"
	case math.IsInf(value, -1):
		formatted = "-.inf"
	}
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!float", Value: formatted}
}

func validateReferencePath(path string) error {
	if strings.TrimSpace(path) == "" || strings.HasPrefix(path, "/") || strings.HasSuffix(path, "/") || strings.Contains(path, "//") {
		return errors.New("reference path must be a canonical relative Firestore document path")
	}
	parts := strings.Split(path, "/")
	if len(parts)%2 != 0 {
		return errors.New("reference path must identify a Firestore document")
	}
	return nil
}

func isFinite(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0)
}

func sortedKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
