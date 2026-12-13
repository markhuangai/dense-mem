package transfer

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/jsonstrict"
)

const messageType = "dense-mem-transfer+jws"
const envelopeType = "dense-mem-transfer+jwe"

func Digest(data []byte) string {
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:])
}

func Fingerprint(identity Identity) string {
	var signing, encryption jose.JSONWebKey
	if json.Unmarshal(identity.SigningKey, &signing) != nil || json.Unmarshal(identity.EncryptionKey, &encryption) != nil {
		return ""
	}
	signatureThumbprint, err := signing.Thumbprint(crypto.SHA256)
	if err != nil {
		return ""
	}
	encryptionThumbprint, err := encryption.Thumbprint(crypto.SHA256)
	if err != nil {
		return ""
	}
	data, err := json.Marshal(struct {
		ID         uuid.UUID `json:"id"`
		Signing    string    `json:"signing"`
		Encryption string    `json:"encryption"`
	}{identity.ID, base64.RawURLEncoding.EncodeToString(signatureThumbprint), base64.RawURLEncoding.EncodeToString(encryptionThumbprint)})
	if err != nil {
		return ""
	}
	return Digest(data)
}

func (identity Identity) MarshalJSON() ([]byte, error) {
	var signing, encryption jose.JSONWebKey
	if err := json.Unmarshal(identity.SigningKey, &signing); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(identity.EncryptionKey, &encryption); err != nil {
		return nil, err
	}
	signatureJSON, err := json.Marshal(signing.Public())
	if err != nil {
		return nil, err
	}
	encryptionJSON, err := json.Marshal(encryption.Public())
	if err != nil {
		return nil, err
	}
	type plain Identity
	value := plain(identity)
	value.SigningKey, value.EncryptionKey = signatureJSON, encryptionJSON
	return json.Marshal(value)
}

func GenerateIdentity() (*PrivateIdentity, error) {
	public, signing, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	encryption, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	signJSON, err := json.Marshal(jose.JSONWebKey{Key: public})
	if err != nil {
		return nil, err
	}
	encryptionJSON, err := json.Marshal(jose.JSONWebKey{Key: &encryption.PublicKey})
	if err != nil {
		return nil, err
	}
	identity := Identity{ID: uuid.New(), SigningKey: signJSON, EncryptionKey: encryptionJSON}
	identity.Fingerprint = Fingerprint(identity)
	return &PrivateIdentity{Public: identity, SigningKey: signing, EncryptionKey: encryption}, nil
}

func publicKey(raw json.RawMessage, curve string) (any, error) {
	var fields struct {
		Kty string `json:"kty"`
		Crv string `json:"crv"`
		X   string `json:"x"`
		Y   string `json:"y,omitempty"`
	}
	if err := jsonstrict.Decode(bytes.NewReader(raw), &fields, 1024); err != nil || fields.Crv != curve {
		return nil, ErrDenied
	}
	if (curve == "Ed25519" && (fields.Kty != "OKP" || fields.Y != "")) || (curve == "P-256" && fields.Kty != "EC") {
		return nil, ErrDenied
	}
	var key jose.JSONWebKey
	if err := json.Unmarshal(raw, &key); err != nil || !key.Valid() || !key.IsPublic() {
		return nil, ErrDenied
	}
	switch key.Key.(type) {
	case ed25519.PublicKey:
		if curve != "Ed25519" {
			return nil, ErrDenied
		}
	case *ecdsa.PublicKey:
		if curve != "P-256" {
			return nil, ErrDenied
		}
	default:
		return nil, ErrDenied
	}
	return key.Key, nil
}

func ValidateIdentity(identity Identity) error {
	if identity.ID == uuid.Nil || identity.Fingerprint == "" || Fingerprint(identity) != identity.Fingerprint {
		return ErrDenied
	}
	if _, err := publicKey(identity.SigningKey, "Ed25519"); err != nil {
		return err
	}
	_, err := publicKey(identity.EncryptionKey, "P-256")
	return err
}

func ValidatePrivateIdentity(identity *PrivateIdentity) error {
	if identity == nil || len(identity.SigningKey) != ed25519.PrivateKeySize || identity.EncryptionKey == nil || ValidateIdentity(identity.Public) != nil {
		return ErrIntegrity
	}
	signing, err := json.Marshal(jose.JSONWebKey{Key: identity.SigningKey.Public()})
	if err != nil {
		return ErrIntegrity
	}
	encryption, err := json.Marshal(jose.JSONWebKey{Key: &identity.EncryptionKey.PublicKey})
	if err != nil {
		return ErrIntegrity
	}
	actual := Identity{ID: identity.Public.ID, SigningKey: signing, EncryptionKey: encryption}
	if Fingerprint(actual) != identity.Public.Fingerprint {
		return ErrIntegrity
	}
	return nil
}

func ValidatePairing(request PairingRequest, now time.Time) error {
	if request.Protocol != Protocol || request.Purpose != "preview" || request.ID == uuid.Nil ||
		!request.ExpiresAt.After(now) || request.ExpiresAt.After(now.Add(PairingTTL)) {
		return ErrInvalid
	}
	challenge, err := base64.RawURLEncoding.DecodeString(request.Challenge)
	if err != nil || len(challenge) != 32 {
		return ErrInvalid
	}
	return ValidateIdentity(request.Destination)
}

func RandomChallenge() (string, error) {
	var value [32]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(value[:]), nil
}

func Sign(identity *PrivateIdentity, payload any) (string, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.EdDSA, Key: identity.SigningKey}, (&jose.SignerOptions{}).WithType(messageType))
	if err != nil {
		return "", err
	}
	signed, err := signer.Sign(data)
	if err != nil {
		return "", err
	}
	return signed.CompactSerialize()
}

func checkHeader(value string, encrypted bool) error {
	first, _, ok := strings.Cut(value, ".")
	if !ok || len(first) > 2048 {
		return ErrDenied
	}
	raw, err := base64.RawURLEncoding.DecodeString(first)
	if err != nil {
		return ErrDenied
	}
	var header struct {
		Algorithm    string          `json:"alg"`
		Type         string          `json:"typ"`
		Encryption   string          `json:"enc,omitempty"`
		EphemeralKey json.RawMessage `json:"epk,omitempty"`
	}
	if err := jsonstrict.Decode(bytes.NewReader(raw), &header, 2048); err != nil {
		return ErrDenied
	}
	if encrypted {
		if header.Algorithm != string(jose.ECDH_ES_A256KW) || header.Encryption != string(jose.A256GCM) || header.Type != envelopeType {
			return ErrDenied
		}
		_, err := publicKey(header.EphemeralKey, "P-256")
		return err
	}
	if header.Algorithm != string(jose.EdDSA) || header.Type != messageType || header.Encryption != "" || len(header.EphemeralKey) != 0 {
		return ErrDenied
	}
	return nil
}

func Verify(identity Identity, compact string, target any) error {
	if len(compact) > MaxWireBytes || checkHeader(compact, false) != nil {
		return ErrDenied
	}
	key, err := publicKey(identity.SigningKey, "Ed25519")
	if err != nil {
		return err
	}
	signed, err := jose.ParseSignedCompact(compact, []jose.SignatureAlgorithm{jose.EdDSA})
	if err != nil || len(signed.Signatures) != 1 {
		return ErrDenied
	}
	payload, err := signed.Verify(key)
	if err != nil {
		return ErrDenied
	}
	if err := jsonstrict.Decode(bytes.NewReader(payload), target, MaxWireBytes); err != nil {
		return ErrInvalid
	}
	return nil
}

func EncryptTo(identity Identity, payload []byte) (string, error) {
	if len(payload) > MaxWireBytes {
		return "", ErrInvalid
	}
	key, err := publicKey(identity.EncryptionKey, "P-256")
	if err != nil {
		return "", err
	}
	encrypter, err := jose.NewEncrypter(jose.A256GCM, jose.Recipient{Algorithm: jose.ECDH_ES_A256KW, Key: key}, (&jose.EncrypterOptions{}).WithType(envelopeType))
	if err != nil {
		return "", err
	}
	value, err := encrypter.Encrypt(payload)
	if err != nil {
		return "", err
	}
	compact, err := value.CompactSerialize()
	if err != nil {
		return "", err
	}
	if len(compact) > MaxWireBytes {
		return "", ErrInvalid
	}
	return compact, nil
}

func Decrypt(identity *PrivateIdentity, compact string) ([]byte, error) {
	if len(compact) > MaxWireBytes || checkHeader(compact, true) != nil {
		return nil, ErrDenied
	}
	value, err := jose.ParseEncryptedCompact(compact, []jose.KeyAlgorithm{jose.ECDH_ES_A256KW}, []jose.ContentEncryption{jose.A256GCM})
	if err != nil {
		return nil, ErrDenied
	}
	payload, err := value.Decrypt(identity.EncryptionKey)
	if err != nil || len(payload) > MaxWireBytes {
		return nil, ErrDenied
	}
	return payload, nil
}

func Seal(sender *PrivateIdentity, recipient Identity, message Message) (string, error) {
	if err := ValidateIdentity(recipient); err != nil {
		return "", err
	}
	message.PayloadDigest = Digest(message.Payload)
	signed, err := Sign(sender, message)
	if err != nil {
		return "", err
	}
	return EncryptTo(recipient, []byte(signed))
}

func Open(recipient *PrivateIdentity, sender Identity, envelope string, now time.Time) (*Message, error) {
	raw, err := Decrypt(recipient, envelope)
	if err != nil {
		return nil, err
	}
	var message Message
	if err := Verify(sender, string(raw), &message); err != nil {
		return nil, err
	}
	if message.Protocol != Protocol || message.Method != "POST" || message.Route != Route || message.From != sender.ID || message.To != recipient.Public.ID ||
		message.PairingID == uuid.Nil || message.OperationID == uuid.Nil || message.Nonce == uuid.Nil ||
		message.IssuedAt.After(now.Add(30*time.Second)) || message.IssuedAt.Before(now.Add(-2*time.Minute)) ||
		!message.ExpiresAt.After(now) || message.ExpiresAt.After(message.IssuedAt.Add(2*time.Minute)) ||
		Digest(message.Payload) != message.PayloadDigest {
		return nil, ErrDenied
	}
	return &message, nil
}

func DecodePayload(message *Message, target any) error {
	if message == nil {
		return ErrInvalid
	}
	if err := jsonstrict.Decode(bytes.NewReader(message.Payload), target, MaxWireBytes); err != nil {
		return fmt.Errorf("%w: payload shape", ErrInvalid)
	}
	return nil
}
