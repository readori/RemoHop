package desktop

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/hostd"
)

// The Settings page sets the two-step check up in a real browser (see
// testdata/totp_setup.js), in English and Chinese.
func TestTOTPSetupBrowser(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	if err := exec.Command("node", "-e", "require('playwright')").Run(); err != nil {
		t.Skip("the playwright module is not available to node (NODE_PATH)")
	}
	a, srv := startApp(t, "")
	if err := a.FinishSetup(serverNone, "", ""); err != nil {
		t.Fatal(err)
	}
	// What only the phone knows: the codes for the key the page shows.
	codes := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		if r.URL.Query().Get("state") != "" {
			on, _, _ := hostd.TOTPStatus(a.dir)
			json.NewEncoder(w).Encode(map[string]bool{"on": on})
			return
		}
		secret, err := auth.DecodeTOTPSecret(r.URL.Query().Get("secret"))
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		right := auth.TOTPCode(secret, time.Now())
		wrong := "000000"
		if _, ok := auth.TOTPMatch(secret, wrong, time.Now()); ok {
			wrong = "111111"
		}
		json.NewEncoder(w).Encode(map[string]string{"right": right, "wrong": wrong})
	}))
	defer codes.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", filepath.Join("testdata", "totp_setup.js"))
	cmd.Env = append(os.Environ(), "PAGE_URL="+srv.URL(), "CODE_URL="+codes.URL)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("browser script: %v\n%s\n%s", err, stdout.String(), stderr.String())
	}
	_, j, ok := strings.Cut(stdout.String(), "RESULT ")
	if !ok {
		t.Fatalf("no result:\n%s\n%s", stdout.String(), stderr.String())
	}
	var res struct {
		Fatal    string
		Errors   []string
		Problems []string
		Checked  int
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(j)), &res); err != nil {
		t.Fatalf("result %s: %v", j, err)
	}
	if res.Fatal != "" || len(res.Errors) > 0 {
		t.Fatalf("page: %s %q", res.Fatal, res.Errors)
	}
	for _, p := range res.Problems {
		t.Error(p)
	}
	if res.Checked < 24 {
		t.Errorf("only %d checks ran", res.Checked)
	}
}
