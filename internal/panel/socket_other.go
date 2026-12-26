//go:build !linux && !darwin

package panel

import (
	"errors"
	"net"
)

func listenLocal(string, string) (net.Listener, error) {
	return nil, errors.New("local control requires Unix peer credentials and directory locking")
}
