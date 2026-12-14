package transfer

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestTeamTransferAuthenticatedRecipientEnvelope(t *testing.T) {
	a, err := GenerateIdentity()
	require.NoError(t, err)
	b, err := GenerateIdentity()
	require.NoError(t, err)
	c, err := GenerateIdentity()
	require.NoError(t, err)
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	message, err := newMessage(a, b.Public.ID, uuid.New(), uuid.New(), "part", struct {
		Ordinal int `json:"ordinal"`
	}{38}, now)
	require.NoError(t, err)
	envelope, err := Seal(a, b.Public, message)
	require.NoError(t, err)
	opened, err := Open(b, a.Public, envelope, now)
	require.NoError(t, err)
	require.Equal(t, message.OperationID, opened.OperationID)
	require.Equal(t, message.Payload, opened.Payload)
	_, err = Open(c, a.Public, envelope, now)
	require.ErrorIs(t, err, ErrDenied)
	_, err = Open(b, c.Public, envelope, now)
	require.ErrorIs(t, err, ErrDenied)
	_, err = Open(b, a.Public, envelope, now.Add(2*time.Minute))
	require.ErrorIs(t, err, ErrDenied)
	_, err = Open(b, a.Public, envelope[:len(envelope)-1]+"!", now)
	require.ErrorIs(t, err, ErrDenied)
	wrong := message
	wrong.To = c.Public.ID
	wrongEnvelope, err := Seal(a, b.Public, wrong)
	require.NoError(t, err)
	_, err = Open(b, a.Public, wrongEnvelope, now)
	require.ErrorIs(t, err, ErrDenied)
}

func TestTeamTransferRejectsUnexpectedJOSEHeader(t *testing.T) {
	identity, err := GenerateIdentity()
	require.NoError(t, err)
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.EdDSA, Key: identity.SigningKey}, (&jose.SignerOptions{}).WithType(messageType).WithHeader("jku", "https://keys.example.test"))
	require.NoError(t, err)
	signed, err := signer.Sign([]byte(`{"value":true}`))
	require.NoError(t, err)
	compact, err := signed.CompactSerialize()
	require.NoError(t, err)
	var value struct {
		Value bool `json:"value"`
	}
	require.ErrorIs(t, Verify(identity.Public, compact, &value), ErrDenied)
}

func TestTeamTransferIdentityFingerprintIgnoresJSONFieldOrder(t *testing.T) {
	identity, err := GenerateIdentity()
	require.NoError(t, err)
	reordered := identity.Public
	var fields map[string]any
	require.NoError(t, json.Unmarshal(identity.Public.SigningKey, &fields))
	reordered.SigningKey, err = json.Marshal(fields)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(identity.Public.EncryptionKey, &fields))
	delete(fields, "kty")
	fields["kty"] = "EC"
	reordered.EncryptionKey, err = json.Marshal(fields)
	require.NoError(t, err)
	require.NoError(t, ValidateIdentity(reordered))
	originalJSON, err := json.Marshal(identity.Public)
	require.NoError(t, err)
	reorderedJSON, err := json.Marshal(reordered)
	require.NoError(t, err)
	require.JSONEq(t, string(originalJSON), string(reorderedJSON))
	require.Equal(t, string(originalJSON), string(reorderedJSON))
}

func TestTeamTransferIdentityAndEnvelopeBoundaries(t *testing.T) {
	source, err := GenerateIdentity()
	require.NoError(t, err)
	other, err := GenerateIdentity()
	require.NoError(t, err)
	require.ErrorIs(t, ValidatePrivateIdentity(nil), ErrIntegrity)
	mixed := *source
	mixed.EncryptionKey = other.EncryptionKey
	require.ErrorIs(t, ValidatePrivateIdentity(&mixed), ErrIntegrity)
	swapped := source.Public
	swapped.SigningKey, swapped.EncryptionKey = swapped.EncryptionKey, swapped.SigningKey
	swapped.Fingerprint = Fingerprint(swapped)
	require.ErrorIs(t, ValidateIdentity(swapped), ErrDenied)
	_, err = Seal(source, swapped, Message{})
	require.ErrorIs(t, err, ErrDenied)
	_, err = EncryptTo(swapped, []byte("data"))
	require.ErrorIs(t, err, ErrDenied)
	for _, size := range []int{MaxWireBytes, MaxWireBytes + 1} {
		_, err := EncryptTo(other.Public, make([]byte, size))
		require.ErrorIs(t, err, ErrInvalid)
	}
	_, err = Decrypt(other, "not-an-envelope")
	require.ErrorIs(t, err, ErrDenied)
	signed, err := Sign(source, struct{ Extra bool }{true})
	require.NoError(t, err)
	require.ErrorIs(t, Verify(swapped, signed, &Message{}), ErrDenied)
	require.ErrorIs(t, Verify(source.Public, signed, &Message{}), ErrInvalid)
	require.ErrorIs(t, DecodePayload(nil, &Selection{}), ErrInvalid)
	require.ErrorIs(t, DecodePayload(&Message{Payload: json.RawMessage(`{"unknown":true}`)}, &Selection{}), ErrInvalid)
}
