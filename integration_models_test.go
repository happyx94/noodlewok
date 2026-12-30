//go:build integration

package noodlewok

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Model metadata: reads the __metadata__ block of testdata/comfyui/noodlewok_meta.safetensors, which CI copies into
// ComfyUI's models/loras folder, and checks that a missing file and a non-.safetensors name both get a 404.
func TestIntegrationModelMetadata(t *testing.T) {
	c := itClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	m, err := c.ModelMetadata(ctx, "loras", "noodlewok_meta.safetensors")
	if err != nil {
		t.Fatal(err)
	}
	if m["ss_base_model_version"] != "sdxl_base_v1-0" || m["ss_output_name"] != "noodlewok-fixture" || len(m) != 2 {
		t.Fatalf("metadata: %v", m)
	}
	for _, name := range []string{"noodlewok_missing.safetensors", "noodlewok_meta.ckpt"} {
		var he *HTTPError
		if _, err := c.ModelMetadata(ctx, "loras", name); !errors.As(err, &he) || he.StatusCode != 404 {
			t.Errorf("%s: %v", name, err)
		}
	}
}
