//go:build windows

package config

import (
	"bytes"
	"log"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// TestEnvelopeKeyFileAccessWarning proves the ACL inspection accepts the
// owner-only file the proxy creates and warns about any other reader, including
// the null DACL that grants everyone access.
func TestEnvelopeKeyFileAccessWarning(t *testing.T) {
	path := filepath.Join(t.TempDir(), "envelope.key")
	warning := func() string {
		t.Helper()
		var logged bytes.Buffer
		old := log.Writer()
		log.SetOutput(&logged)
		defer log.SetOutput(old)
		if _, err := initEnvelopeKeyFile(path); err != nil {
			t.Fatal(err)
		}
		return logged.String()
	}
	if got := warning(); got != "" {
		t.Fatalf("the created key file warned: %s", got)
	}

	world, err := windows.CreateWellKnownSid(windows.WinWorldSid)
	if err != nil {
		t.Fatal(err)
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	allow := func(sid *windows.SID, access windows.ACCESS_MASK) windows.EXPLICIT_ACCESS {
		return windows.EXPLICIT_ACCESS{
			AccessPermissions: access,
			AccessMode:        windows.GRANT_ACCESS,
			Inheritance:       windows.NO_INHERITANCE,
			Trustee: windows.TRUSTEE{
				TrusteeForm:  windows.TRUSTEE_IS_SID,
				TrusteeValue: windows.TrusteeValueFromSID(sid),
			},
		}
	}
	shared, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{
		allow(user.User.Sid, windows.GENERIC_ALL),
		allow(world, windows.GENERIC_READ),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		acl  *windows.ACL
		want string
	}{
		"another reader": {shared, world.String()},
		"null DACL":      {nil, "everyone"},
	} {
		if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
			windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, tc.acl, nil); err != nil {
			t.Fatal(err)
		}
		if got := warning(); !strings.Contains(got, tc.want) {
			t.Errorf("%s: warning = %q, want it to name %s", name, got, tc.want)
		}
	}
}
