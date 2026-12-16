package org

import (
	"errors"
	"fmt"
	"strings"
)

// reservedNames are names a gateway site's own paths use, which a
// namespace of that name would never reach: /install.sh is the installer
// (#70).
var reservedNames = map[string]bool{"v1": true, "api": true, "new": true, "settings": true, "account": true,
	"signin": true, "login": true, "keys": true, "logout": true, "admin": true, "orgs": true, "welcome": true, "static": true,
	"install.sh": true}

// CheckNewName reports why name may not name a new organization or
// personal namespace, nil if it may: it is ValidName, and none of a site's
// own paths. The gateway and the CLI check it alike, the CLI before it
// creates anything (#70).
func CheckNewName(name string) error {
	if !ValidName(name) {
		return errors.New("a name is letters, digits, '.', '-' and '_', at most 63 of them, starting with a letter or a digit")
	}
	if reservedNames[strings.ToLower(name)] {
		return fmt.Errorf("%q is reserved", name)
	}
	return nil
}
