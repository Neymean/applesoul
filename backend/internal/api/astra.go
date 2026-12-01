package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"

	"appleseum/backend/internal/fault"
	"appleseum/backend/internal/wire"
)

const (
	astraRepository = "Neymean/ipa_download"
	astraMaxSize    = 1_000_000_000
)

// astraUpload sends one library file directly to an existing GitHub release.
func (a *Server) astraUpload(r *http.Request, v visit, input wire.Selection) (wire.FileExport, error) {
	var result wire.FileExport
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	token := strings.TrimSpace(os.Getenv("ASTRA_GITHUB_TOKEN"))
	if a.cfg.Public || err != nil || !peer.Addr().Unmap().IsLoopback() || token == "" {
		return result, fault.NotFound
	}
	tag := strings.TrimSpace(r.URL.Query().Get("tag"))
	if tag == "" || len(tag) > 200 || tag == "." || tag == ".." {
		return result, fault.InvalidRequest
	}
	if err := input.For(wire.LibraryTable); err != nil {
		return result, err
	}
	if input.Filter != nil || len(input.Ids) != 1 {
		return result, fault.InvalidSelection
	}
	id, err := a.library.Prepare(r.Context(), &v.space.Exports, v.actor.Scope(), input)
	if err != nil {
		return result, err
	}
	files, release, err := a.library.Open(r.Context(), &v.space.Exports, v.actor.Scope(), id)
	if err != nil {
		return result, err
	}
	defer release()
	if len(files) != 1 {
		return result, fault.InvalidSelection
	}
	if files[0].Info.Size() > astraMaxSize {
		return result, fault.FileTooLarge
	}
	file, err := os.Open(a.db.PackagePath(files[0].Id))
	if err != nil {
		return result, fault.MissingPackage
	}
	defer file.Close()
	result.Url, err = sendAstraFile(r.Context(), token, tag, files[0].Name, file, files[0].Info.Size())
	return result, err
}

func sendAstraFile(ctx context.Context, token, tag, name string, file io.Reader, size int64) (string, error) {
	client := &http.Client{
		Timeout: 45 * time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	var release struct {
		UploadUrl string `json:"upload_url"`
		Draft     bool   `json:"draft"`
		Assets    []struct {
			Name string `json:"name"`
		} `json:"assets"`
	}
	endpoint := "https://api.github.com/repos/" + astraRepository + "/releases/tags/" + url.PathEscape(tag)
	if err := astraRequest(ctx, client, token, http.MethodGet, endpoint, nil, 0, &release); err != nil {
		return "", err
	}
	if release.Draft {
		return "", fault.ActionUnavailable
	}
	for _, asset := range release.Assets {
		if strings.EqualFold(name, asset.Name) {
			return "", fault.SharingDuplicate
		}
	}
	upload, _, _ := strings.Cut(release.UploadUrl, "{")
	destination, err := url.Parse(upload)
	if err != nil || destination.Scheme != "https" || destination.Host != "uploads.github.com" ||
		destination.User != nil || !strings.HasPrefix(destination.Path, "/repos/"+astraRepository+"/releases/") {
		return "", fault.ServerUnavailable
	}
	destination.RawQuery = url.Values{"name": {name}}.Encode()
	var asset struct {
		Url   string `json:"browser_download_url"`
		State string `json:"state"`
		Size  int64  `json:"size"`
	}
	if err := astraRequest(ctx, client, token, http.MethodPost, destination.String(), file, size, &asset); err != nil {
		return "", err
	}
	if asset.State != "uploaded" || asset.Size != size ||
		!strings.HasPrefix(asset.Url, "https://github.com/"+astraRepository+"/releases/download/") {
		return "", fault.ServerUnavailable
	}
	return asset.Url, nil
}

func astraRequest(ctx context.Context, client *http.Client, token, method, endpoint string, body io.Reader, size int64, output any) error {
	request, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return fault.InvalidRequest
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("User-Agent", "Applesoul")
	if body != nil {
		request.Header.Set("Content-Type", "application/octet-stream")
		request.ContentLength = size
	}
	response, err := client.Do(request)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return fault.Canceled
		}
		return fault.ServerUnavailable
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusNotFound, http.StatusUnauthorized, http.StatusForbidden:
		return fault.ActionUnavailable
	case http.StatusUnprocessableEntity:
		return fault.SharingDuplicate
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 ||
		json.NewDecoder(io.LimitReader(response.Body, 4_000_000)).Decode(output) != nil {
		return fault.ServerUnavailable
	}
	return nil
}
