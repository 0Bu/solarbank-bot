package solix

import (
	"crypto/aes"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"strings"
	"testing"
)

func TestServerPublicKeyIsValidP256(t *testing.T) {
	raw, err := hex.DecodeString(ServerPublicKeyHex)
	if err != nil {
		t.Fatalf("decode hex: %v", err)
	}
	if len(raw) != 65 || raw[0] != 0x04 {
		t.Fatalf("expected 65-byte uncompressed key, got len=%d prefix=0x%02x", len(raw), raw[0])
	}
	if _, err := ecdh.P256().NewPublicKey(raw); err != nil {
		t.Fatalf("ServerPublicKeyHex is not a valid P-256 point: %v", err)
	}
}

func TestEncryptLoginPasswordRoundTrip(t *testing.T) {
	// Generate a test "server" P-256 keypair to prove the ECDH + AES-256-CBC + PKCS#7 round-trip.
	serverPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate server key: %v", err)
	}
	serverPubHex := hex.EncodeToString(serverPriv.PublicKey().Bytes())

	clientPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate client key: %v", err)
	}

	passwords := []string{
		"a",
		"16-byte-exact-pw",
		"Complex!Pass#2026_with_unicode_äöü",
	}

	for _, want := range passwords {
		clientPubHex, encB64, err := encryptLoginPasswordWithKey(want, clientPriv, serverPubHex)
		if err != nil {
			t.Fatalf("encrypt(%q): %v", want, err)
		}
		if len(clientPubHex) != 130 || !strings.HasPrefix(clientPubHex, "04") {
			t.Fatalf("unexpected client pubkey format: len=%d", len(clientPubHex))
		}

		// Server-side decryption using server private key + client public key.
		clientPubBytes, err := hex.DecodeString(clientPubHex)
		if err != nil {
			t.Fatalf("decode client pub hex: %v", err)
		}
		clientPub, err := ecdh.P256().NewPublicKey(clientPubBytes)
		if err != nil {
			t.Fatalf("parse client pub: %v", err)
		}
		shared, err := serverPriv.ECDH(clientPub)
		if err != nil {
			t.Fatalf("server ECDH: %v", err)
		}
		ct, err := base64.StdEncoding.DecodeString(encB64)
		if err != nil {
			t.Fatalf("decode base64: %v", err)
		}
		got, err := aesCBCDecrypt(ct, shared, shared[:aes.BlockSize])
		if err != nil {
			t.Fatalf("decrypt: %v", err)
		}
		if string(got) != want {
			t.Errorf("decrypted password = %q, want %q", string(got), want)
		}
	}
}

func TestEncryptLoginPasswordProductionKey(t *testing.T) {
	pub1, enc1, err := EncryptLoginPassword("secret-pass")
	if err != nil {
		t.Fatalf("EncryptLoginPassword: %v", err)
	}
	pub2, enc2, err := EncryptLoginPassword("secret-pass")
	if err != nil {
		t.Fatalf("EncryptLoginPassword second call: %v", err)
	}
	if pub1 == pub2 || enc1 == enc2 {
		t.Fatal("ephemeral ECDH keys should produce distinct public keys and ciphertexts per login")
	}
}

func TestComputeGToken(t *testing.T) {
	// md5("12345") = 827ccb0eea8a706c4c34a16891f84e7b
	if got := ComputeGToken("12345"); got != "827ccb0eea8a706c4c34a16891f84e7b" {
		t.Errorf("ComputeGToken(\"12345\") = %q, want 827ccb0eea8a706c4c34a16891f84e7b", got)
	}
}
