//go:build integration

package noodlewok

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// User data files: write, refuse to overwrite, read, list, move and delete, in a folder of their own under
// workflows/ so the web app's sidebar would list them.
func TestIntegrationUserData(t *testing.T) {
	c := itClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	dir := "workflows/noodlewok-it-" + newUUID()[:8]
	name := dir + "/my flow ü.json"
	body := []byte(`{"nodes": [], "links": []}`)
	// Delete what a failed run leaves behind. Empty folders can't be removed through the API.
	t.Cleanup(func() {
		for _, p := range []string{name, dir + "/sub/b.json", dir + "/renamed/c.json"} {
			_ = c.DeleteUserFile(context.Background(), p)
		}
	})

	if _, err := c.UserFiles(ctx, dir, &UserFilesOptions{Recurse: true}); !errors.Is(err, ErrUserFileNotFound) {
		t.Fatalf("listing a missing folder: %v", err)
	}
	f, err := c.WriteUserFile(ctx, name, body, nil)
	if err != nil {
		t.Fatal(err)
	}
	if f.Path != name || f.Size != int64(len(body)) || f.Modified.IsZero() {
		t.Fatalf("written: %+v", f)
	}
	if _, err := c.WriteUserFile(ctx, name, []byte("{}"), nil); !errors.Is(err, ErrUserFileExists) {
		t.Fatalf("second write without Overwrite: %v", err)
	}
	got, err := c.ReadUserFile(ctx, name)
	if err != nil || string(got) != string(body) {
		t.Fatalf("read back: %q %v", got, err)
	}
	if _, err := c.WriteUserFile(ctx, dir+"/sub/b.json", []byte("{}"), nil); err != nil {
		t.Fatal(err)
	}
	if f, err := c.WriteUserFile(ctx, dir+"/sub/b.json", []byte("[]"), &UserFileOptions{Overwrite: true}); err != nil || f.Size != 2 {
		t.Fatalf("overwrite: %+v %v", f, err)
	}
	if got, err := c.ReadUserFile(ctx, dir+"/sub/b.json"); err != nil || string(got) != "[]" {
		t.Fatalf("read overwritten: %q %v", got, err)
	}

	top, err := c.UserFiles(ctx, dir, nil)
	if err != nil || len(top) != 1 || top[0].Path != name {
		t.Fatalf("list: %+v %v", top, err)
	}
	all, err := c.UserFiles(ctx, dir, &UserFilesOptions{Recurse: true})
	if err != nil || len(all) != 2 {
		t.Fatalf("recursive list: %+v %v", all, err)
	}
	paths := []string{all[0].Path, all[1].Path}
	if !(strings.Join(paths, ",") == name+","+dir+"/sub/b.json" || strings.Join(paths, ",") == dir+"/sub/b.json,"+name) {
		t.Fatalf("recursive paths: %v", paths)
	}

	moved, err := c.MoveUserFile(ctx, top[0].Path, dir+"/renamed/c.json", nil)
	if err != nil || moved.Path != dir+"/renamed/c.json" || moved.Size != int64(len(body)) {
		t.Fatalf("move: %+v %v", moved, err)
	}
	if _, err := c.MoveUserFile(ctx, dir+"/sub/b.json", dir+"/renamed/c.json", nil); !errors.Is(err, ErrUserFileExists) {
		t.Fatalf("move onto an existing file without Overwrite: %v", err)
	}
	if _, err := c.MoveUserFile(ctx, dir+"/sub/b.json", dir+"/renamed", nil); !errors.Is(err, ErrUserFileExists) {
		t.Fatalf("move onto an existing folder without Overwrite: %v", err)
	}
	if _, err := c.ReadUserFile(ctx, name); !errors.Is(err, ErrUserFileNotFound) {
		t.Fatalf("read after move: %v", err)
	}
	if got, err := c.ReadUserFile(ctx, dir+"/renamed/c.json"); err != nil || string(got) != string(body) {
		t.Fatalf("read moved: %q %v", got, err)
	}

	for _, p := range []string{dir + "/renamed/c.json", dir + "/sub/b.json"} {
		if err := c.DeleteUserFile(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.DeleteUserFile(ctx, dir+"/sub/b.json"); !errors.Is(err, ErrUserFileNotFound) {
		t.Fatalf("second delete: %v", err)
	}
	if left, err := c.UserFiles(ctx, dir, &UserFilesOptions{Recurse: true}); err != nil || len(left) != 0 {
		t.Fatalf("left over: %+v %v", left, err)
	}
	if _, err := c.ReadUserFile(ctx, "../comfy.settings.json"); err == nil || errors.Is(err, ErrUserFileNotFound) {
		t.Fatalf("path outside the user folder: %v", err)
	}
}

func TestIntegrationSettings(t *testing.T) {
	c := itClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	id := "Noodlewok.Test." + newUUID()[:8]
	if v, err := c.Setting(ctx, id); err != nil || v != nil {
		t.Fatalf("unset: %s %v", v, err)
	}
	if err := c.SetSetting(ctx, id, map[string]any{"n": 3}); err != nil {
		t.Fatal(err)
	}
	v, err := c.Setting(ctx, id)
	var got struct{ N int }
	if err != nil || json.Unmarshal(v, &got) != nil || got.N != 3 {
		t.Fatalf("read back: %s %v", v, err)
	}
	if err := c.SetSettings(ctx, map[string]any{id + ".b": "x"}); err != nil {
		t.Fatal(err)
	}
	all, err := c.Settings(ctx)
	if err != nil || string(all[id+".b"]) != `"x"` || all[id] == nil {
		t.Fatalf("settings: %v %v", all, err)
	}
}
