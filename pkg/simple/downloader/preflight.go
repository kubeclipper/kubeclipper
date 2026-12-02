/*
 * Copyright KubeClipper Authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package downloader

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

const (
	maxManifestBytes        = 1 << 20
	configArchiveDigestSize = 16 // MD5 size in the existing package manifest format.
)

// ConfigArchiveDigest resolves the configuration archive by the same source and manifest as DownloadConfigs.
func (dl *Downloader) ConfigArchiveDigest() (string, error) {
	body, err := dl.openArtifact(ManifestFilename)
	if err != nil {
		return "", err
	}
	defer body.Close()

	data, err := io.ReadAll(io.LimitReader(body, maxManifestBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxManifestBytes {
		return "", fmt.Errorf("package manifest exceeds %d bytes", maxManifestBytes)
	}
	var manifest []ManifestElement
	if err := json.Unmarshal(data, &manifest); err != nil {
		return "", fmt.Errorf("decode package manifest: %w", err)
	}
	var digest string
	for _, item := range manifest {
		if item.Name != ConfigFilename {
			continue
		}
		value, err := hex.DecodeString(item.Digest)
		if err != nil || len(value) != configArchiveDigestSize || digest != "" {
			return "", fmt.Errorf("package manifest has an invalid or duplicate %s digest", ConfigFilename)
		}
		digest = strings.ToLower(item.Digest)
	}
	if digest == "" {
		return "", fmt.Errorf("package manifest has no %s digest", ConfigFilename)
	}
	return digest, nil
}

func (dl *Downloader) OpenConfigArchive() (io.ReadCloser, error) {
	return dl.openArtifact(ConfigFilename)
}

func (dl *Downloader) openArtifact(name string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(dl.ctx, http.MethodGet, dl.baseURI+"/"+name, http.NoBody)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("read package %s: %s", name, resp.Status)
	}
	return resp.Body, nil
}
