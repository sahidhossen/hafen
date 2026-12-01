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
	_ "embed"

	servingv1alpha1 "github.com/sahidhossen/hafen/api/v1alpha1"
)

// DefaultDownloaderImage is the image of the weight download init container.
// The pinned vLLM CPU image already ships huggingface_hub, is multi-arch and
// is on the node for every vLLM CPU pod (ADR 0014).
const DefaultDownloaderImage = VLLMCPUImage

// EnvHFToken is the variable huggingface_hub reads its token from.
const EnvHFToken = "HF_TOKEN"

// HubCacheDir is the huggingface_hub cache every download pod of a model
// shares, so concurrent pods fetch each file once (ADR 0014).
const HubCacheDir = ModelMountPath + "/hub"

//go:embed download.py
var downloadScript string

// Download is the init container that fills the weight cache with one model
// version before the model server starts.
type Download struct {
	Image          string
	Command        []string
	Env            []EnvVar
	ModelMountPath string
}

// NewDownload returns the init container that downloads model into
// ModelPath(model) with image. A second pod of the same version finds the
// cached copy and exits at once.
func NewDownload(model servingv1alpha1.ModelSource, image string) (Download, error) {
	id, revision, err := modelVersion(model)
	if err != nil {
		return Download{}, err
	}
	return Download{
		Image:   image,
		Command: []string{"python3", "-c", downloadScript},
		Env: []EnvVar{
			{Name: EnvModelPath, Value: modelDir(id, revision)},
			{Name: EnvModelID, Value: id},
			{Name: EnvModelRevision, Value: revision},
			{Name: "HF_HOME", Value: ModelMountPath},
			{Name: "HF_HUB_CACHE", Value: HubCacheDir},
			{Name: "HF_HUB_DISABLE_PROGRESS_BARS", Value: "1"},
			{Name: "PYTHONUNBUFFERED", Value: "1"},
		},
		ModelMountPath: ModelMountPath,
	}, nil
}
