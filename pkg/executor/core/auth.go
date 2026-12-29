/*
Copyright © 2024-2026 Daniele Rondina <geaaru@macaronios.org>
See AUTHORS and LICENSE for the license details and contributors.
*/
package core

import (
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"time"

	"golang.org/x/crypto/ssh"
)

// NewSigner loads a private key, optionally encrypted.
func NewSigner(privateKey, privateKeyPass string) (ssh.Signer, error) {
	var err error
	var signer ssh.Signer

	// Analyze key to check is valid and/or encrypted.
	pemblock, _ := pem.Decode([]byte(privateKey))
	if pemblock == nil {
		return nil, fmt.Errorf("Pem decode failed, no key found")
	}

	// Check if the key is encrypted.
	// NOTE: IsEncryptedPEMBlock and DecryptPEMBlock are deprecated
	//       in go. This code must be reviewed.
	if x509.IsEncryptedPEMBlock(pemblock) {
		if privateKeyPass == "" {
			return nil, fmt.Errorf("Found private key encrypted but no password defined.")
		}

		// decrypt PEM
		pemblock.Bytes, err = x509.DecryptPEMBlock(pemblock,
			[]byte(privateKeyPass))
		if err != nil {
			return nil, fmt.Errorf("error on decrypting PEM: %s", err.Error())
		}

		switch pemblock.Type {
		case "RSA PRIVATE KEY":
			key, err := x509.ParsePKCS1PrivateKey(pemblock.Bytes)
			if err != nil {
				return nil, fmt.Errorf("Parsing PKCS private key failed %v", err)
			}
			// generate signer instance from key
			return ssh.NewSignerFromKey(key)

		case "EC PRIVATE KEY":
			key, err := x509.ParseECPrivateKey(pemblock.Bytes)
			if err != nil {
				return nil, fmt.Errorf("Parsing EC private key failed %v", err)
			}

			// generate signer instance from key
			return ssh.NewSignerFromKey(key)
			/*
				convert key to PEM decoded:
				privkeyBytes, _ := x509.MarshalECPrivateKey(key)
				s.PrivateKey = string(pem.EncodeToMemory(
					&pem.Block{
						Type:  "EC PRIVATE KEY",
						Bytes: privkeyBytes,
					},
				))
			*/

		case "DSA PRIVATE KEY":
			key, err := ssh.ParseDSAPrivateKey(pemblock.Bytes)
			if err != nil {
				return nil, fmt.Errorf("Parsing DSA private key failed %v", err)
			}
			return ssh.NewSignerFromKey(key)
		default:
			return nil, fmt.Errorf("Parsing private key failed, unsupported key type %q", pemblock.Type)
		}
	} else {
		// OPENSSH are not detected as PEM encrypted.
		if privateKeyPass == "" {
			signer, err = ssh.ParsePrivateKey([]byte(privateKey))
		} else {
			signer, err = ssh.ParsePrivateKeyWithPassphrase(
				[]byte(privateKey),
				[]byte(privateKeyPass),
			)
		}

	}

	return signer, err
}

// NewClientConfig prepares the authentication with a password or with a private
// key.
func NewClientConfig(user, pass,
	privateKey, privateKeyPass string, timeout *uint) (*ssh.ClientConfig, error) {
	// NOTE: The verification of the host key is configured by Connect.
	conf := &ssh.ClientConfig{
		User: user,
	}

	if pass != "" {
		conf.Auth = []ssh.AuthMethod{
			ssh.Password(pass),
			ssh.KeyboardInteractive(
				func(user, instruction string, questions []string, echos []bool) (answers []string, err error) {
					answers = make([]string, len(questions))
					// The second parameter is unused
					for n := range questions {
						answers[n] = pass
					}
					return answers, nil
				}),
		}
	} else {
		signer, err := NewSigner(privateKey, privateKeyPass)
		if err != nil {
			return nil, err
		}

		conf.Auth = []ssh.AuthMethod{
			ssh.PublicKeys(signer),
		}

	}

	if timeout != nil {
		conf.Timeout = time.Duration(*timeout) * time.Second
	}

	return conf, nil
}
