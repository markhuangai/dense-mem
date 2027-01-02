package postgres

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	contract "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	"github.com/stretchr/testify/require"
)

func TestStoredEquivalenceRecordDecodeRetainsClosedValidation(t *testing.T) {
	record := storedGroup(2)
	body, err := json.Marshal(record)
	require.NoError(t, err)
	decoded, err := decodeRecord(body)
	require.NoError(t, err)
	require.Equal(t, record, decoded)
	for name, input := range map[string]string{
		"unknown field":          strings.TrimSuffix(string(body), "}") + `,"extra":true}`,
		"unknown nested field":   strings.Replace(string(body), `"members":`, `"extra":true,"members":`, 1),
		"oversized body":         strings.Repeat(" ", 65537),
		"trailing value":         string(body) + `{}`,
		"distant trailing value": string(body) + strings.Repeat(" ", 700) + `{}`,
		"non-JSON whitespace":    string(body) + "\u00a0",
		"malformed JSON":         string(body[:len(body)-1]),
		"invalid domain kind":    strings.Replace(string(body), `"evidence_group"`, `"unsupported"`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := decodeRecord([]byte(input))
			require.Error(t, err)
			decoder := newStoredRecordDecoder()
			_, err = decoder.decode(body)
			require.NoError(t, err)
			_, err = decoder.decode([]byte(input))
			require.Error(t, err)
		})
	}
}

func storedGroup(size int) contract.Record {
	group := contract.Record{ID: uuid.NewString(), Version: 1, Kind: contract.EvidenceGroup, Fingerprint: testHash("group"), Group: &contract.Group{}}
	for range size {
		source := contract.SourceHandle{Kind: contract.EvidenceSource, ID: uuid.NewString(), Version: 1}
		group.Group.Members = append(group.Group.Members, source)
		group.Sources = append(group.Sources, contract.SourceDependency{SourceHandle: source, Fingerprint: testHash(source.ID)})
	}
	return group
}

func TestStoredGroupDecoderKeepsRowsIndependent(t *testing.T) {
	group := storedGroup(60)
	other := storedGroup(2)
	decoder := newStoredRecordDecoder()
	decoded := []contract.Record{}
	for _, record := range []contract.Record{group, other, group} {
		body, err := json.Marshal(record)
		require.NoError(t, err)
		body = append(body, []byte(strings.Repeat(" \t\r\n", 200))...)
		value, err := decoder.decode(body)
		require.NoError(t, err)
		require.Equal(t, record, value)
		decoded = append(decoded, value)
		for i := range body {
			body[i] = 'x'
		}
	}
	require.Equal(t, group, decoded[0])
	require.Equal(t, other, decoded[1])
	require.Equal(t, group, decoded[2])
}

func testHash(text string) string {
	digest := sha256.Sum256([]byte(text))
	return "sha256:" + hex.EncodeToString(digest[:])
}
