package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"strconv"

	"golang.org/x/crypto/ssh"
)

// generateKey returns (privatePEM, authorizedKeysLine).
func generateKey(kind string, bits int, comment string) (string, string, error) {
	switch kind {
	case "rsa":
		if bits == 0 {
			bits = 3072
		}
		if bits < 2048 {
			return "", "", errors.New("RSA 长度至少 2048")
		}
		priv, err := rsa.GenerateKey(rand.Reader, bits)
		if err != nil {
			return "", "", err
		}
		block := &pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(priv)}
		pemStr := string(pem.EncodeToMemory(block))
		signer, err := ssh.NewSignerFromKey(priv)
		if err != nil {
			return "", "", err
		}
		pub := ssh.MarshalAuthorizedKey(signer.PublicKey())
		return pemStr, string(pub[:len(pub)-1]) + " " + comment, nil
	default: // ed25519
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return "", "", err
		}
		block, err := ssh.MarshalPrivateKey(priv, comment)
		if err != nil {
			return "", "", err
		}
		signer, err := ssh.NewSignerFromKey(priv)
		if err != nil {
			return "", "", err
		}
		sshPub, err := ssh.NewPublicKey(pub)
		if err != nil {
			return "", "", err
		}
		line := string(ssh.MarshalAuthorizedKey(sshPub))
		_ = signer
		return string(pem.EncodeToMemory(block)), line, nil
	}
}

var _ = strconv.Itoa
