package updater

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/creativeprojects/go-selfupdate"
	"github.com/p-lacerda/pontopar-coletor/internal/config"
)

const collectorAsset = "pontopar-coletor_v0.13.0_windows_amd64.exe"

func TestUpdateFromGitHubRelease(t *testing.T) {
	for _, tc := range []struct {
		name          string
		setup         string
		current       string
		badChecksum   bool
		recoveryError error
		wantUpdate    bool
	}{
		{name: "updates running executable", setup: "PontoPar-Setup_v0.13.0_windows_amd64.exe", current: "0.12.4", wantUpdate: true},
		{name: "rejects corrupt download", current: "0.12.4", badChecksum: true},
		{name: "keeps running when recovery is unavailable", current: "0.12.4", recoveryError: errors.New("SCM unavailable")},
		{name: "keeps newer installed version", current: "0.13.1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup := tc.setup
			if setup == "" {
				setup = "PontoPar-Setup_v0.13.0_x64.exe"
			}
			payload := []byte("collector payload")
			hashed := payload
			if tc.badChecksum {
				hashed = []byte("tampered")
			}
			srv := releaseServer(t, setup, payload, hashed)
			source, err := selfupdate.NewGitHubSource(selfupdate.GitHubConfig{EnterpriseBaseURL: srv.URL + "/"})
			if err != nil {
				t.Fatal(err)
			}
			u := &Updater{repo: config.DefaultUpdateRepo, current: tc.current, beforeApply: func() error { return tc.recoveryError }}
			opts := u.releaseConfig(source)
			opts.OS, opts.Arch = "windows", "amd64"
			up, err := selfupdate.NewUpdater(opts)
			if err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(t.TempDir(), "pontopar-coletor.exe")
			original := []byte("installed collector")
			if tc.wantUpdate {
				original = startUpdateVictim(t, target)
			} else if err := os.WriteFile(target, original, 0o755); err != nil {
				t.Fatal(err)
			}
			updated, version, err := u.checkAndApply(t.Context(), up, selfupdate.ParseSlug(u.repo), target)
			if tc.badChecksum && !errors.Is(err, selfupdate.ErrChecksumValidationFailed) {
				t.Fatalf("expected checksum failure, got %v", err)
			}
			if tc.recoveryError != nil && !errors.Is(err, tc.recoveryError) {
				t.Fatalf("expected recovery failure, got %v", err)
			}
			if !tc.badChecksum && tc.recoveryError == nil && err != nil {
				t.Fatal(err)
			}
			if updated != tc.wantUpdate {
				t.Fatalf("updated=%t, want %t", updated, tc.wantUpdate)
			}
			want := original
			if updated {
				want = payload
				if version != "0.13.0" {
					t.Fatalf("version=%q", version)
				}
			}
			got, err := os.ReadFile(target)
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("unexpected executable contents (size %d): %v", len(got), err)
			}
		})
	}
}

func TestLegacyUpdaterSelectsCollector(t *testing.T) {
	payload := []byte("collector payload")
	srv := releaseServer(t, "PontoPar-Setup_v0.13.0_x64.exe", payload, payload)
	source, err := selfupdate.NewGitHubSource(selfupdate.GitHubConfig{EnterpriseBaseURL: srv.URL + "/"})
	if err != nil {
		t.Fatal(err)
	}
	up, err := selfupdate.NewUpdater(selfupdate.Config{
		Source: source, OS: "windows", Arch: "amd64",
		Validator: &selfupdate.ChecksumValidator{UniqueFilename: "checksums.txt"},
	})
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "pontopar-coletor.exe")
	startUpdateVictim(t, target)
	rel, err := up.UpdateCommand(t.Context(), target, "0.12.4", selfupdate.ParseSlug(config.DefaultUpdateRepo))
	if err != nil {
		t.Fatal(err)
	}
	if rel.AssetName != collectorAsset {
		t.Fatalf("legacy selected %s", rel.AssetName)
	}
	got, err := os.ReadFile(target)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("legacy failed to replace executable: %v", err)
	}
}

func releaseServer(t *testing.T, setup string, payload, hashed []byte) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch filepath.Base(r.URL.Path) {
		case "releases":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `[{"tag_name":"v0.13.0","assets":[{"id":1,"name":%q},{"id":2,"name":%q},{"id":3,"name":"checksums.txt"}]}]`, setup, collectorAsset)
		case "1":
			http.Error(w, "installer must not be downloaded", http.StatusBadRequest)
		case "2":
			_, _ = w.Write(payload)
		case "3":
			fmt.Fprintf(w, "%x  %s\n", sha256.Sum256(hashed), collectorAsset)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func startUpdateVictim(t *testing.T, target string) []byte {
	t.Helper()
	source, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, original, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(target, "-test.run=^TestUpdateVictimProcess$")
	cmd.Env = append(os.Environ(), "PONTOPAR_UPDATE_VICTIM=1")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	ready := make(chan error, 1)
	go func() {
		_, err := io.ReadFull(stdout, make([]byte, 1))
		ready <- err
	}()
	select {
	case err := <-ready:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("update target did not start")
	}
	return original
}

func TestUpdateVictimProcess(t *testing.T) {
	if os.Getenv("PONTOPAR_UPDATE_VICTIM") == "1" {
		fmt.Print("ready")
		time.Sleep(time.Minute)
	}
}
