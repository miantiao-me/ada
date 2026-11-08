package ada

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/zalando/go-keyring"
	ss "github.com/zalando/go-keyring/secret_service"
)

const (
	secretBusName = "org.freedesktop.secrets"
	secretBusPath = "/org/freedesktop/secrets"
)

func init() {
	if runtime.GOOS == "linux" {
		systemKeychain = keychainAccess{getLinuxSecret, setLinuxSecret, deleteLinuxSecret}
	}
}

func linuxSecretAttributes(service, account string) map[string]string {
	if service == "ada" {
		return map[string]string{"service": service, "account": account}
	}
	return map[string]string{"service": service, "username": account}
}

func searchLinuxSecrets(ctx context.Context, conn *dbus.Conn, attrs map[string]string) (unlocked, locked []dbus.ObjectPath, err error) {
	err = conn.Object(secretBusName, secretBusPath).CallWithContext(ctx, "org.freedesktop.Secret.Service.SearchItems", 0, attrs).Store(&unlocked, &locked)
	return unlocked, locked, err
}

func getLinuxSecret(service, account string) (string, error) {
	svc, err := ss.NewSecretService()
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	unlocked, locked, err := searchLinuxSecrets(ctx, svc.Conn, linuxSecretAttributes(service, account))
	if err != nil {
		return "", err
	}
	if len(unlocked) == 0 {
		if len(locked) == 0 {
			return "", keyring.ErrNotFound
		}
		if err := svc.Unlock(locked[0]); err != nil {
			return "", err
		}
		unlocked = locked[:1]
	}
	session, err := svc.OpenSession()
	if err != nil {
		return "", err
	}
	defer svc.Close(session)
	secret, err := svc.GetSecret(unlocked[0], session.Path())
	if err != nil {
		return "", err
	}
	return string(secret.Value), nil
}

func setLinuxSecret(service, account, value string) error {
	svc, err := ss.NewSecretService()
	if err != nil {
		return err
	}
	collection := svc.Object(secretBusName, secretBusPath+"/aliases/default")
	if err := svc.Unlock(collection.Path()); err != nil {
		return err
	}
	session, err := svc.OpenSession()
	if err != nil {
		return err
	}
	defer svc.Close(session)
	attrs := linuxSecretAttributes(service, account)
	if err := svc.CreateItem(collection, "ada: "+account, attrs, ss.NewSecret(session.Path(), value)); err != nil {
		return err
	}
	// The Secret Service library can report success after a dismissed prompt.
	// Confirm the value before the caller supersedes an earlier credential.
	items, err := svc.SearchItems(collection, attrs)
	if err != nil {
		return err
	}
	if len(items) != 0 {
		stored, err := svc.GetSecret(items[0], session.Path())
		if err != nil {
			return err
		}
		if string(stored.Value) == value {
			return nil
		}
	}
	return errors.New("the Secret Service did not save the credential")
}

func deleteLinuxSecret(service, account string) error {
	svc, err := ss.NewSecretService()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	unlocked, locked, err := searchLinuxSecrets(ctx, svc.Conn, linuxSecretAttributes(service, account))
	if err != nil {
		return err
	}
	if len(unlocked)+len(locked) == 0 {
		return keyring.ErrNotFound
	}
	for _, item := range locked {
		if err := svc.Unlock(item); err != nil {
			return err
		}
	}
	for _, item := range append(unlocked, locked...) {
		if err := svc.Delete(item); err != nil {
			return err
		}
	}
	return nil
}

func linuxSecretNames() []string {
	conn, err := dbus.SessionBus()
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var names []string
	for _, search := range []map[string]string{{"service": "ada"}, {"username": "ada"}} {
		unlocked, locked, err := searchLinuxSecrets(ctx, conn, search)
		if err != nil {
			continue
		}
		for _, path := range append(unlocked, locked...) {
			var attrs dbus.Variant
			item := conn.Object(secretBusName, path)
			if err := item.CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0, "org.freedesktop.Secret.Item", "Attributes").Store(&attrs); err != nil {
				continue
			}
			values, _ := attrs.Value().(map[string]string)
			if values["service"] == "ada" {
				if name, ok := values["account"]; ok {
					names = append(names, name)
				}
			} else if name, ok := strings.CutPrefix(values["service"], "ada:"); ok {
				names = append(names, name)
			}
		}
	}
	return names
}
