package resource

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	captainv1 "github.com/benthosdev/benthos-captain/api/v1alpha1"
)

// ReleaseHashAnnotation is set on the Benthos Deployment pod template and the
// Benthos ConfigMap. It records the release hash of the Pipeline spec that the
// resources were rendered from. Because the annotation is part of the pod
// template it makes Kubernetes roll the Deployment whenever the rendered
// release changes, without needing an imperative "restart" annotation.
const ReleaseHashAnnotation = "captain.benthos.dev/release-hash"

// ReleaseHash returns a stable hash of every Pipeline spec field that affects
// the rendered Benthos workload. Replica count is intentionally excluded: a
// replica change does not roll the pod template, it scales the Deployment.
//
// The hash is computed over canonical JSON so that equivalent JSON documents
// (for example differing only in whitespace) produce the same hash and do not
// trigger spurious rollouts of the whole pipeline.
func ReleaseHash(spec captainv1.PipelineSpec) (string, error) {
	config := json.RawMessage("null")
	if spec.Config != nil && len(spec.Config.Raw) > 0 {
		config = canonicalJSON(spec.Config.Raw)
	}

	payload := struct {
		Config          json.RawMessage   `json:"config"`
		ConfigFiles     map[string]string `json:"configFiles,omitempty"`
		Image           string            `json:"image,omitempty"`
		ImagePullSecret string            `json:"imagePullSecret,omitempty"`
		Env             []struct {
			Name      string          `json:"name"`
			Value     string          `json:"value,omitempty"`
			ValueFrom json.RawMessage `json:"valueFrom,omitempty"`
		} `json:"env,omitempty"`
	}{
		Config:          config,
		ConfigFiles:     spec.ConfigFiles,
		Image:           spec.Image,
		ImagePullSecret: spec.ImagePullSecret,
	}
	for _, env := range spec.Env {
		e := struct {
			Name      string          `json:"name"`
			Value     string          `json:"value,omitempty"`
			ValueFrom json.RawMessage `json:"valueFrom,omitempty"`
		}{Name: env.Name, Value: env.Value}
		if env.ValueFrom != nil {
			// json.Marshal cannot fail for these API types; fall back to the
			// zero value if it somehow does.
			if raw, err := json.Marshal(env.ValueFrom); err == nil {
				e.ValueFrom = raw
			}
		}
		payload.Env = append(payload.Env, e)
	}

	// encoding/json sorts map keys and struct fields are emitted in a fixed
	// order, so the encoded payload is deterministic.
	data, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// canonicalJSON re-encodes a JSON document in a deterministic form. If the
// document cannot be parsed it is hashed verbatim.
func canonicalJSON(raw []byte) json.RawMessage {
	var decoded interface{}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return json.RawMessage(raw)
	}
	encoded, err := json.Marshal(decoded)
	if err != nil {
		return json.RawMessage(raw)
	}
	return json.RawMessage(encoded)
}
