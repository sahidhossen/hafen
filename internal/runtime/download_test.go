/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package runtime

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	servingv1alpha1 "github.com/sahidhossen/hafen/api/v1alpha1"
)

func TestNewDownload(t *testing.T) {
	got, err := NewDownload(servingv1alpha1.ModelSource{Source: "hf://Qwen/Qwen3-0.6B", Revision: "refs/pr/1"}, "img:1")
	if err != nil {
		t.Fatal(err)
	}
	want := Download{
		Image:   "img:1",
		Command: []string{"python3", "-c", downloadScript},
		Env: []EnvVar{
			{Name: "MODEL_PATH", Value: "/models/hf/Qwen/Qwen3-0.6B/refs/pr/1"},
			{Name: "MODEL_ID", Value: "Qwen/Qwen3-0.6B"},
			{Name: "MODEL_REVISION", Value: "refs/pr/1"},
			{Name: "HF_HOME", Value: "/models"},
			{Name: "HF_HUB_CACHE", Value: "/models/hub"},
			{Name: "HF_HUB_DISABLE_PROGRESS_BARS", Value: "1"},
			{Name: "PYTHONUNBUFFERED", Value: "1"},
		},
		ModelMountPath: "/models",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("NewDownload() = %+v, want %+v", got, want)
	}
	if _, err := NewDownload(servingv1alpha1.ModelSource{Source: "s3://bucket/model"}, "img:1"); err == nil {
		t.Error("NewDownload() with a non hf source: want error")
	}
}

// fakeHub stands in for huggingface_hub. snapshot_download records each call
// with its ignore patterns and fills a hub cache the way the real one does,
// with snapshot symlinks into blobs. FAKE_MODE makes it fail or play the pod
// that wins a race, and FAKE_FILES lists the files of the repo.
const fakeHub = `
import os

def list_repo_files(repo_id, revision=None):
    return os.environ["FAKE_FILES"].split(",")

def snapshot_download(repo_id, revision, cache_dir, ignore_patterns):
    with open(os.environ["FAKE_CALLS"], "a") as f:
        f.write(f"{repo_id}@{revision} ignore={','.join(ignore_patterns)}\n")
    repo = os.path.join(cache_dir, "models--" + repo_id.replace("/", "--"))
    blobs = os.path.join(repo, "blobs")
    os.makedirs(blobs, exist_ok=True)
    if os.environ.get("FAKE_MODE") == "fail":
        open(os.path.join(blobs, "w.incomplete"), "w").close()
        raise OSError("404 Client Error")
    snap = os.path.join(repo, "snapshots", "0123")
    os.makedirs(os.path.join(snap, "sub"), exist_ok=True)
    for blob, name, content in [("w", "model.safetensors", "mine"), ("c", "sub/config.json", "{}")]:
        with open(os.path.join(blobs, blob), "w") as f:
            f.write(content)
        link = os.path.join(snap, name)
        os.symlink(os.path.relpath(os.path.join(blobs, blob), os.path.dirname(link)), link)
    if os.environ.get("FAKE_MODE") == "race":
        dest = os.environ["MODEL_PATH"]
        os.makedirs(dest)
        with open(os.path.join(dest, "model.safetensors"), "w") as f:
            f.write("theirs")
        open(os.path.join(dest, ".hafen-complete"), "w").close()
    return snap
`

func TestDownloadScript(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not found")
	}
	hub := t.TempDir()
	if err := os.WriteFile(filepath.Join(hub, "huggingface_hub.py"), []byte(fakeHub), 0o600); err != nil {
		t.Fatal(err)
	}
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)

	tests := []struct {
		name string
		// seed prepares the cache before the script runs.
		seed  func(t *testing.T, dest string)
		mode  string
		files string
		// wantOutput is a substring of the script output.
		wantOutput  string
		wantErr     bool
		wantCalls   int
		wantContent string
		// wantIgnore lists the ignore patterns the download must pass.
		wantIgnore    []string
		wantNotIgnore []string
		// wantLeftovers are the .download-* directories expected afterwards.
		wantLeftovers []string
	}{
		{
			name: "empty cache downloads", wantCalls: 1, wantContent: "mine",
			wantIgnore: []string{"original/*", "*.pth", "*.gguf", "*.onnx", "*.msgpack", "*.h5", "*.ot", "*.bin", "*.pt"},
		},
		{
			name: "pickles are kept when the repo has no safetensors", files: "config.json,pytorch_model.bin",
			wantCalls: 1, wantContent: "mine", wantIgnore: []string{"original/*"}, wantNotIgnore: []string{"*.bin", "*.pt"},
		},
		{
			name: "cached version is skipped",
			seed: func(t *testing.T, dest string) {
				writeFile(t, filepath.Join(dest, "model.safetensors"), "cached")
				writeFile(t, filepath.Join(dest, ".hafen-complete"), "")
			},
			wantContent: "cached",
		},
		{
			name: "leftovers of an earlier attempt are replaced",
			seed: func(t *testing.T, dest string) {
				writeFile(t, filepath.Join(filepath.Dir(dest), ".download-main-"+host, "stale"), "")
			},
			wantCalls:   1,
			wantContent: "mine",
		},
		{
			name: "stale leftovers of other pods are removed, fresh ones kept",
			seed: func(t *testing.T, dest string) {
				parent := filepath.Dir(dest)
				writeFile(t, filepath.Join(parent, ".download-main-evicted", "w"), "")
				if err := os.Chtimes(filepath.Join(parent, ".download-main-evicted"), old, old); err != nil {
					t.Fatal(err)
				}
				writeFile(t, filepath.Join(parent, ".download-main-running", "w"), "")
			},
			wantCalls:     1,
			wantContent:   "mine",
			wantLeftovers: []string{".download-main-running"},
		},
		{name: "losing a race keeps the winner's copy", mode: "race", wantCalls: 1, wantContent: "theirs"},
		{name: "failed download leaves no cache", mode: "fail", wantErr: true, wantCalls: 1},
		{
			name: "files without a marker fail before downloading",
			seed: func(t *testing.T, dest string) {
				writeFile(t, filepath.Join(dest, "half"), "")
			},
			wantErr:    true,
			wantOutput: "holds files but no .hafen-complete marker",
		},
		{
			name: "an empty directory in the way is replaced",
			seed: func(t *testing.T, dest string) {
				if err := os.MkdirAll(dest, 0o750); err != nil {
					t.Fatal(err)
				}
			},
			wantCalls:   1,
			wantContent: "mine",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			dest := filepath.Join(root, "hf", "org", "model", "main")
			cache := filepath.Join(root, "hub")
			calls := filepath.Join(root, "calls")
			if tt.seed != nil {
				tt.seed(t, dest)
			}
			files := tt.files
			if files == "" {
				files = "config.json,model.safetensors,pytorch_model.bin"
			}

			cmd := exec.CommandContext(t.Context(), python, "-I", "-c", "import sys; sys.path.insert(0, sys.argv[1]); exec(sys.argv[2])",
				hub, downloadScript)
			cmd.Env = []string{
				"MODEL_PATH=" + dest, "MODEL_ID=org/model", "MODEL_REVISION=main", "HF_HUB_CACHE=" + cache,
				"FAKE_CALLS=" + calls, "FAKE_MODE=" + tt.mode, "FAKE_FILES=" + files,
			}
			out, err := cmd.CombinedOutput()
			if (err != nil) != tt.wantErr {
				t.Fatalf("script error = %v, wantErr %v\n%s", err, tt.wantErr, out)
			}
			if !strings.Contains(string(out), tt.wantOutput) {
				t.Errorf("output %q does not contain %q", out, tt.wantOutput)
			}

			log := readFile(t, calls)
			if got := strings.Count(log, "org/model@main"); got != tt.wantCalls {
				t.Errorf("downloads = %d, want %d", got, tt.wantCalls)
			}
			ignored := map[string]bool{}
			if _, list, ok := strings.Cut(strings.TrimSpace(log), "ignore="); ok {
				for p := range strings.SplitSeq(list, ",") {
					ignored[p] = true
				}
			}
			for _, p := range tt.wantIgnore {
				if !ignored[p] {
					t.Errorf("pattern %q is not ignored: %s", p, log)
				}
			}
			for _, p := range tt.wantNotIgnore {
				if ignored[p] {
					t.Errorf("pattern %q is ignored: %s", p, log)
				}
			}

			if tt.wantContent != "" {
				if got := readFile(t, filepath.Join(dest, "model.safetensors")); got != tt.wantContent {
					t.Errorf("cached weights = %q, want %q", got, tt.wantContent)
				}
				if _, err := os.Stat(filepath.Join(dest, ".hafen-complete")); err != nil {
					t.Errorf("marker: %v", err)
				}
			}
			if tt.wantContent == "mine" {
				assertSameFile(t, filepath.Join(dest, "model.safetensors"), filepath.Join(cache, "models--org--model", "blobs", "w"))
				assertSameFile(t, filepath.Join(dest, "sub", "config.json"), filepath.Join(cache, "models--org--model", "blobs", "c"))
			}
			if tt.wantErr {
				if _, err := os.Stat(filepath.Join(dest, ".hafen-complete")); err == nil {
					t.Error("a failed download left a complete marker")
				}
			}
			paths, _ := filepath.Glob(filepath.Join(filepath.Dir(dest), ".download-*"))
			leftovers := make([]string, 0, len(paths))
			for _, p := range paths {
				leftovers = append(leftovers, filepath.Base(p))
			}
			if !slices.Equal(leftovers, tt.wantLeftovers) {
				t.Errorf("temporary directories = %v, want %v", leftovers, tt.wantLeftovers)
			}
		})
	}
}

// assertSameFile checks that the cached weights are a hard link to the hub
// blob, so a version takes its size on disk once.
func assertSameFile(t *testing.T, a, b string) {
	t.Helper()
	ai, err := os.Stat(a)
	if err != nil {
		t.Fatal(err)
	}
	bi, err := os.Stat(b)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(ai, bi) {
		t.Errorf("%s is not a hard link to %s", a, b)
	}
}

func writeFile(t *testing.T, name, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(name)
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
