package ada

import (
	"bytes"
	"encoding/hex"
	"errors"
	"os/exec"
	"strings"

	"github.com/zalando/go-keyring"
)

const securityPath = "/usr/bin/security"

func init() {
	systemKeychain = keychainAccess{getDarwinSecret, setDarwinSecret, keyring.Delete}
}

func getDarwinSecret(service, account string) (string, error) {
	if service != "ada" {
		return keyring.Get(service, account)
	}
	var password bytes.Buffer
	// -g distinguishes binary bytes from a printable string containing hex.
	cmd := exec.Command(securityPath, "find-generic-password", "-s", service, "-a", account, "-g")
	cmd.Stderr = &password
	if err := cmd.Run(); err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 44 {
			return "", keyring.ErrNotFound
		}
		return "", err
	}
	return decodeDarwinPassword(password.String())
}

func decodeDarwinPassword(output string) (string, error) {
	value, ok := strings.CutPrefix(strings.TrimSuffix(output, "\n"), "password: ")
	if ok {
		if value == "" {
			return "", keyring.ErrNotFound
		}
		if strings.HasPrefix(value, `"`) && strings.HasSuffix(value, `"`) && len(value) >= 2 {
			return value[1 : len(value)-1], nil
		}
		if data, encoded := strings.CutPrefix(value, "0x"); encoded {
			raw, _, _ := strings.Cut(data, " ")
			decoded, err := hex.DecodeString(raw)
			return string(decoded), err
		}
	}
	return "", errors.New("unrecognized macOS Keychain password format")
}

var darwinSecurityArg = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

func setDarwinSecret(_, account, value string) error {
	if strings.ContainsAny(account, "\x00\r\n") {
		return errors.New("unsupported macOS Keychain account")
	}
	// Send the password on stdin so it cannot appear in the child arguments.
	flag := "-w"
	if strings.IndexFunc(value, func(r rune) bool { return r < ' ' || r > '~' }) >= 0 {
		flag, value = "-X", hex.EncodeToString([]byte(value))
	}
	command := `add-generic-password -U -s ada -a "` + darwinSecurityArg.Replace(account) +
		`" ` + flag + ` "` + darwinSecurityArg.Replace(value) + "\"\n"
	if len(command) >= 4096 {
		return keyring.ErrSetDataTooBig
	}
	cmd := exec.Command(securityPath, "-qi")
	cmd.Stdin = strings.NewReader(command)
	return cmd.Run()
}
