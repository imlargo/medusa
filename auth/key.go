package auth

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"slices"
	"strings"
)

// The algorithms tokens are signed with, as the "alg" header names them.
const (
	algHS256 = "HS256"
	algEdDSA = "EdDSA"
	algES256 = "ES256"
	algRS256 = "RS256"
)

// What a JWK says about a key (RFC 7517, RFC 8037).
const (
	jwkTypeOKP    = "OKP"
	jwkTypeEC     = "EC"
	jwkTypeRSA    = "RSA"
	jwkCurveEd    = "Ed25519"
	jwkCurveP256  = "P-256"
	jwkUseSign    = "sig"
	minRSAKeyBits = 2048

	// A P-256 coordinate is 32 bytes, and 0x04 starts a point written as
	// both of them.
	p256CoordinateSize = 32
	uncompressedPoint  = 0x04

	pemTypePrivate = "PRIVATE KEY"
	pemBegin       = "-----BEGIN "
)

// jwksCacheControl is how long a client may keep the key set without asking
// again. A verifier that meets a key it does not know asks at once, so this
// only bounds how long a removed key is still trusted.
const jwksCacheControl = "public, max-age=300"

// SigningKey is a key a [JWT] signs and verifies tokens with: an Ed25519 key
// pair, from [Ed25519Key] or [ParseKeys], or a shared secret, from
// [SecretKey].
type SigningKey struct {
	alg string
	// id is the "kid" of the tokens the key signs. A secret has none.
	id      string
	secret  []byte
	private ed25519.PrivateKey
}

// SecretKey is a secret shared by everyone who signs and verifies: tokens
// are HS256 and carry no key ID. It is what [NewJWT] uses. In
// [NewJWTWithKeys] it lets a deployment move to key pairs without refusing
// the tokens it has already signed.
func SecretKey(secret string) SigningKey {
	return SigningKey{alg: algHS256, secret: []byte(secret)}
}

// Ed25519Key is a key pair: tokens are signed with the private key (EdDSA)
// and anyone verifies them with the public one, which [JWT.JWKS] publishes.
// The key's ID is the thumbprint of its public key (RFC 7638), so it is the
// same in every process and nobody has to name it.
func Ed25519Key(private ed25519.PrivateKey) SigningKey {
	key := SigningKey{alg: algEdDSA, private: private}
	// A key of another size is refused by NewJWTWithKeys, which can return
	// an error; its public half cannot even be read.
	if len(private) == ed25519.PrivateKeySize {
		key.id = ed25519Thumbprint(key.public())
	}
	return key
}

// ID is the key's ID, the "kid" header of the tokens it signs. It is empty
// for a [SecretKey].
func (k SigningKey) ID() string { return k.id }

func (k SigningKey) public() ed25519.PublicKey {
	public, _ := k.private.Public().(ed25519.PublicKey)
	return public
}

// validate reports why the key cannot be used.
func (k SigningKey) validate() error {
	switch k.alg {
	case algHS256:
		if len(k.secret) == 0 {
			return errors.New("jwt: secret can't be empty")
		}
	case algEdDSA:
		if len(k.private) != ed25519.PrivateKeySize {
			return errors.New("jwt: an Ed25519 private key has the wrong size")
		}
	default:
		return errors.New("jwt: a signing key comes from SecretKey, Ed25519Key or ParseKeys")
	}
	return nil
}

// ParseKeys reads Ed25519 private keys from PEM, one block after another,
// in the order they are written. It is how keys come from configuration:
//
//	openssl genpkey -algorithm ed25519
//
// prints one block. Each is PKCS #8 ("BEGIN PRIVATE KEY"). Text between the
// blocks is ignored, and no error quotes the input: it holds private keys.
func ParseKeys(pemData string) ([]SigningKey, error) {
	var keys []SigningKey
	rest := []byte(pemData)
	for {
		var block *pem.Block
		if block, rest = pem.Decode(rest); block == nil {
			break
		}
		if block.Type != pemTypePrivate {
			return nil, fmt.Errorf("jwt: key %d is a %q PEM block, want %q (PKCS #8)", len(keys)+1, block.Type, pemTypePrivate)
		}
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("jwt: key %d is not a PKCS #8 private key", len(keys)+1)
		}
		private, ok := parsed.(ed25519.PrivateKey)
		if !ok {
			return nil, fmt.Errorf("jwt: key %d is not an Ed25519 key", len(keys)+1)
		}
		keys = append(keys, Ed25519Key(private))
	}
	if len(keys) == 0 {
		return nil, errors.New("jwt: no PEM block with a private key was found")
	}
	// pem.Decode passes over a block it cannot read, a truncated or badly
	// escaped one, and goes on to the next. Dropping it in silence would
	// let the second key sign in place of the first.
	if blocks := strings.Count(pemData, pemBegin); blocks != len(keys) {
		return nil, fmt.Errorf("jwt: %d of the %d PEM blocks could not be read", blocks-len(keys), blocks)
	}
	return keys, nil
}

// jwk is a public key as a JSON Web Key. Only public members exist here, so
// a private key cannot be written by mistake.
type jwk struct {
	Type      string `json:"kty"`
	ID        string `json:"kid,omitempty"`
	Use       string `json:"use,omitempty"`
	Algorithm string `json:"alg,omitempty"`
	Curve     string `json:"crv,omitempty"`
	X         string `json:"x,omitempty"`
	Y         string `json:"y,omitempty"`
	N         string `json:"n,omitempty"`
	E         string `json:"e,omitempty"`
}

type jwkSet struct {
	Keys []jwk `json:"keys"`
}

// ed25519Thumbprint is the RFC 7638 thumbprint of an Ed25519 public key:
// the SHA-256 of its required members, in lexical order, with no space.
func ed25519Thumbprint(public ed25519.PublicKey) string {
	canonical := `{"crv":"` + jwkCurveEd + `","kty":"` + jwkTypeOKP + `","x":"` + base64.RawURLEncoding.EncodeToString(public) + `"}`
	sum := sha256.Sum256([]byte(canonical))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// publicKey returns the key a JWK describes, for the algorithm alg. It
// refuses a key that is not for signatures, one that names another
// algorithm, and one whose type alg cannot use.
func (k jwk) publicKey(alg string) (any, error) {
	if k.Use != "" && k.Use != jwkUseSign {
		return nil, errors.New("the key is not for signatures")
	}
	if k.Algorithm != "" && k.Algorithm != alg {
		return nil, fmt.Errorf("the key is for %s", k.Algorithm)
	}

	switch alg {
	case algEdDSA:
		x, err := base64.RawURLEncoding.DecodeString(k.X)
		if k.Type != jwkTypeOKP || k.Curve != jwkCurveEd || err != nil || len(x) != ed25519.PublicKeySize {
			return nil, errors.New("the key is not an Ed25519 public key")
		}
		return ed25519.PublicKey(x), nil

	case algES256:
		x, errX := base64.RawURLEncoding.DecodeString(k.X)
		y, errY := base64.RawURLEncoding.DecodeString(k.Y)
		if k.Type != jwkTypeEC || k.Curve != jwkCurveP256 || errX != nil || errY != nil || len(x) != p256CoordinateSize || len(y) != p256CoordinateSize {
			return nil, errors.New("the key is not a P-256 public key")
		}
		// The uncompressed form of a point: 0x04, X, Y. Parsing it refuses
		// a point that is not on the curve.
		public, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), slices.Concat([]byte{uncompressedPoint}, x, y))
		if err != nil {
			return nil, errors.New("the key is not a point of P-256")
		}
		return public, nil

	case algRS256:
		n, errN := base64.RawURLEncoding.DecodeString(k.N)
		e, errE := base64.RawURLEncoding.DecodeString(k.E)
		if k.Type != jwkTypeRSA || errN != nil || errE != nil || len(e) == 0 || len(e) > 4 {
			return nil, errors.New("the key is not an RSA public key")
		}
		exponent := 0
		for _, b := range e {
			exponent = exponent<<8 | int(b)
		}
		public := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: exponent}
		if public.N.BitLen() < minRSAKeyBits || public.E < 3 || public.E%2 == 0 {
			return nil, fmt.Errorf("the RSA key is weaker than %d bits", minRSAKeyBits)
		}
		return public, nil
	}
	return nil, fmt.Errorf("%s is not an algorithm keys are read for", alg)
}

// encodeJWKS is the key set a JWT publishes: the public half of every key
// pair. A secret is never in it.
func encodeJWKS(keys []SigningKey) ([]byte, error) {
	set := jwkSet{Keys: []jwk{}}
	for _, key := range keys {
		if key.alg != algEdDSA {
			continue
		}
		set.Keys = append(set.Keys, jwk{
			Type:      jwkTypeOKP,
			ID:        key.id,
			Use:       jwkUseSign,
			Algorithm: algEdDSA,
			Curve:     jwkCurveEd,
			X:         base64.RawURLEncoding.EncodeToString(key.public()),
		})
	}
	return json.Marshal(set)
}

// jwksHandler serves an encoded key set to GET and HEAD.
func jwksHandler(body []byte) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", strings.Join([]string{http.MethodGet, http.MethodHead}, ", "))
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		header := w.Header()
		header.Set("Content-Type", "application/jwk-set+json")
		header.Set("Cache-Control", jwksCacheControl)
		if r.Method == http.MethodHead {
			return
		}
		_, _ = w.Write(body)
	})
}
