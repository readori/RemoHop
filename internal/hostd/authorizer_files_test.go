package hostd_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/readori/RemoHop/internal/grant"
	"github.com/readori/RemoHop/internal/hostd"
	"github.com/readori/RemoHop/internal/svc/fs/rfs"
)

// An authorizer's grant with files:read lists and reads files, as an
// owner's grant does: the file service's scope comes from the session's
// grant, not from the host's own grants.
func TestAuthorizerFiles(t *testing.T) {
	h, _ := ownedHost(t, hostd.Config{})
	clientDir, key := keyClient(t, h)
	setAuthz(key, &grant.Grant{Name: "team.ops", Allow: []string{"files:read"}})
	defer setAuthz(key, nil)
	conn, err := keyLogin(t, h, clientDir)
	if err != nil {
		t.Fatal(err)
	}
	d := t.TempDir()
	os.WriteFile(filepath.Join(d, "a"), []byte("x"), 0o644)
	c, err := rfs.NewClient(testCtx(t), conn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ents, err := c.ReadDir(testCtx(t), d)
	if err != nil || len(ents) != 1 {
		t.Fatalf("listing under an authorizer's grant: %v %v", ents, err)
	}
	if err := c.Mkdir(testCtx(t), filepath.Join(d, "b"), 0o755); err == nil {
		t.Fatal("files:read made a directory")
	}
}
