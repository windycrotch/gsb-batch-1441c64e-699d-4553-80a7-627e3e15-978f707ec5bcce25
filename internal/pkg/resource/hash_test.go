package resource

import (
	"testing"

	captainv1 "github.com/benthosdev/benthos-captain/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
)

func specWith(rawConfig string) captainv1.PipelineSpec {
	return captainv1.PipelineSpec{
		Replicas: 1,
		Config:   &apiextensionsv1.JSON{Raw: []byte(rawConfig)},
	}
}

func TestReleaseHashStableAcrossFormatting(t *testing.T) {
	a, err := ReleaseHash(specWith(`{"input":{"generate":{}},"output":{"stdout":{}}}`))
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	b, err := ReleaseHash(specWith("{\n  \"output\": {\"stdout\": {}},\n  \"input\": {\"generate\": {}}\n}"))
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	if a != b {
		t.Fatalf("semantically equal configs produced different hashes:\n%s\n%s", a, b)
	}
}

func TestReleaseHashChangesWithConfig(t *testing.T) {
	a, _ := ReleaseHash(specWith(`{"input":{"generate":{"count":1}}}`))
	b, _ := ReleaseHash(specWith(`{"input":{"generate":{"count":2}}}`))
	if a == b {
		t.Fatalf("different configs produced the same hash %q", a)
	}
}

func TestReleaseHashIncludesAllRenderedFields(t *testing.T) {
	base := specWith(`{"input":{"generate":{}}}`)

	variants := map[string]func(*captainv1.PipelineSpec){
		"configFiles":     func(s *captainv1.PipelineSpec) { s.ConfigFiles = map[string]string{"a.txt": "x"} },
		"image":           func(s *captainv1.PipelineSpec) { s.Image = "other:tag" },
		"imagePullSecret": func(s *captainv1.PipelineSpec) { s.ImagePullSecret = "secret" },
		"env": func(s *captainv1.PipelineSpec) {
			s.Env = []corev1.EnvVar{{Name: "A", Value: "1"}}
		},
	}

	baseHash, _ := ReleaseHash(base)
	for name, mutate := range variants {
		s := base
		mutate(&s)
		h, err := ReleaseHash(s)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if h == baseHash {
			t.Fatalf("%s did not change the release hash", name)
		}
	}
}

func TestReleaseHashIgnoresReplicas(t *testing.T) {
	// Replica changes scale the Deployment; they must not roll the pod
	// template, otherwise a scale-up would restart every pipeline.
	a := specWith(`{"input":{"generate":{}}}`)
	a.Replicas = 1
	b := a
	b.Replicas = 3

	ha, _ := ReleaseHash(a)
	hb, _ := ReleaseHash(b)
	if ha != hb {
		t.Fatalf("replica change altered the release hash: %s != %s", ha, hb)
	}
}

func TestConfigMapDataAlwaysHasMainConfig(t *testing.T) {
	data := ConfigMapData(captainv1.PipelineSpec{})
	if _, ok := data["benthos.yaml"]; !ok {
		t.Fatalf("benthos.yaml missing from empty spec: %v", data)
	}

	spec := specWith(`{"input":{"generate":{}}}`)
	spec.ConfigFiles = map[string]string{"cat.txt": "meow"}
	data = ConfigMapData(spec)
	if data["benthos.yaml"] != `{"input":{"generate":{}}}` {
		t.Fatalf("unexpected main config: %q", data["benthos.yaml"])
	}
	if data["cat.txt"] != "meow" {
		t.Fatalf("config file missing: %v", data)
	}
}
