package keys

import (
	"bytes"
	"context"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"fmt"

	"golang.org/x/crypto/ssh"
)

// SSH signatures (M6.G1): the SSHSIG format of OpenSSH's PROTOCOL.sshsig, which git checks
// natively with gpg.format=ssh and an allowed-signers file. The signer signs the SSHSIG
// signed-data blob, which holds the message's SHA-512, with raw ed25519.

// SSHSigNamespace is the namespace git signs commits and tags in.
const SSHSigNamespace = "git"

// SSHSign signs msg for org with s and returns the armored signature, as git puts it in a
// commit's gpgsig header or after a tag's message.
func SSHSign(ctx context.Context, s Signer, org int64, msg []byte) ([]byte, SigningKey, error) {
	h := sha512.Sum512(msg)
	var signed []byte
	signed = append(signed, "SSHSIG"...)
	signed = sshString(signed, []byte(SSHSigNamespace))
	signed = sshString(signed, nil) // reserved
	signed = sshString(signed, []byte("sha512"))
	signed = sshString(signed, h[:])
	sig, key, err := s.Sign(ctx, org, signed)
	if err != nil {
		return nil, SigningKey{}, err
	}
	pub, err := ssh.NewPublicKey(key.Public)
	if err != nil {
		return nil, SigningKey{}, fmt.Errorf("keys: sshsig: %w", err)
	}
	var blob []byte
	blob = append(blob, "SSHSIG"...)
	blob = binary.BigEndian.AppendUint32(blob, 1)
	blob = sshString(blob, pub.Marshal())
	blob = sshString(blob, []byte(SSHSigNamespace))
	blob = sshString(blob, nil)
	blob = sshString(blob, []byte("sha512"))
	blob = sshString(blob, ssh.Marshal(ssh.Signature{Format: ssh.KeyAlgoED25519, Blob: sig}))
	return armorSSHSig(blob), key, nil
}

func sshString(b, s []byte) []byte {
	b = binary.BigEndian.AppendUint32(b, uint32(len(s))) // #nosec G115 -- small, ours
	return append(b, s...)
}

// armorSSHSig wraps blob as ssh-keygen -Y sign does: base64 in 76-column lines.
func armorSSHSig(blob []byte) []byte {
	enc := base64.StdEncoding.EncodeToString(blob)
	var b bytes.Buffer
	b.WriteString("-----BEGIN SSH SIGNATURE-----\n")
	for len(enc) > 76 {
		b.WriteString(enc[:76] + "\n")
		enc = enc[76:]
	}
	b.WriteString(enc + "\n-----END SSH SIGNATURE-----\n")
	return b.Bytes()
}

// SSHAuthorizedKey is a key's public half as an authorized_keys or allowed-signers line's
// key part: "ssh-ed25519 AAAA...".
func SSHAuthorizedKey(k SigningKey) (string, error) {
	pub, err := ssh.NewPublicKey(k.Public)
	if err != nil {
		return "", err
	}
	return string(bytes.TrimSpace(ssh.MarshalAuthorizedKey(pub))), nil
}
