package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"appleseum/backend/internal/fault"
	"appleseum/backend/internal/wire"

	"github.com/hyperion-cs/appleseum/applekit/ipa"
)

const (
	astraRepository = "Neymean/ipa_download"
	astraMaxSize    = 2_147_483_648
	astraHost       = "astra-install.toorfiin.workers.dev"
	astraTestHost   = "astra-install-test.toorfiin.workers.dev"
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
	if files[0].Info.Size() >= astraMaxSize {
		return result, fault.FileTooLarge
	}
	file, err := os.Open(a.db.PackagePath(files[0].Id))
	if err != nil {
		return result, fault.MissingPackage
	}
	defer file.Close()
	result.Url, err = sendAstraFile(r.Context(), token, tag, files[0].Name, file, files[0].Info.Size(), false, false)
	return result, err
}

var errAstraReleaseMissing = errors.New("astra release missing")

func sendAstraFile(ctx context.Context, token, tag, name string, file io.Reader, size int64, reuse, createRelease bool) (string, error) {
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
			Name   string `json:"name"`
			Url    string `json:"browser_download_url"`
			Digest string `json:"digest"`
			State  string `json:"state"`
			Size   int64  `json:"size"`
		} `json:"assets"`
	}
	endpoint := "https://api.github.com/repos/" + astraRepository + "/releases/tags/" + url.PathEscape(tag)
	err := astraRequest(ctx, client, token, http.MethodGet, endpoint, nil, 0, &release)
	if errors.Is(err, errAstraReleaseMissing) && createRelease {
		payload, marshalErr := json.Marshal(map[string]any{
			"tag_name": tag, "name": tag, "make_latest": "false",
		})
		if marshalErr != nil {
			return "", fault.ServerUnavailable
		}
		err = astraRequest(ctx, client, token, http.MethodPost,
			"https://api.github.com/repos/"+astraRepository+"/releases",
			bytes.NewReader(payload), int64(len(payload)), &release)
		if errors.Is(err, fault.SharingDuplicate) {
			err = astraRequest(ctx, client, token, http.MethodGet, endpoint, nil, 0, &release)
		}
	}
	if errors.Is(err, errAstraReleaseMissing) {
		return "", fault.NotFound
	}
	if err != nil {
		return "", err
	}
	if release.Draft {
		return "", fault.ActionUnavailable
	}
	for _, asset := range release.Assets {
		if !strings.EqualFold(name, asset.Name) {
			continue
		}
		if !reuse || asset.Name != name || asset.Size != size || asset.State != "uploaded" ||
			!strings.HasPrefix(asset.Url, "https://github.com/"+astraRepository+"/releases/download/") {
			return "", fault.SharingDuplicate
		}
		digest := sha256.New()
		if _, err := io.Copy(digest, file); err != nil {
			return "", fault.MissingPackage
		}
		if asset.Digest != "sha256:"+hex.EncodeToString(digest.Sum(nil)) {
			return "", fault.SharingDuplicate
		}
		return asset.Url, nil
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
		contentType := "application/octet-stream"
		if request.URL.Host == "api.github.com" {
			contentType = "application/json"
		}
		request.Header.Set("Content-Type", contentType)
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
	case http.StatusNotFound:
		if method == http.MethodGet && request.URL.Host == "api.github.com" {
			return errAstraReleaseMissing
		}
		return fault.NotFound
	case http.StatusUnauthorized, http.StatusForbidden:
		return fault.InvalidCredentials
	case http.StatusUnprocessableEntity:
		return fault.SharingDuplicate
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 ||
		json.NewDecoder(io.LimitReader(response.Body, 4_000_000)).Decode(output) != nil {
		return fault.ServerUnavailable
	}
	return nil
}

type astraCredentials struct {
	mu            sync.Mutex
	githubToken   string
	session       string
	expires       time.Time
}

func (a *Server) astraLocal(r *http.Request) bool {
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	return !a.cfg.Public && err == nil && peer.Addr().Unmap().IsLoopback()
}

func (a *Server) astraLogin(w http.ResponseWriter, r *http.Request, _ visit) error {
	if !a.astraLocal(r) || os.Getenv("ASTRA_TEST_MODE") != "1" {
		return fault.NotFound
	}
	var input struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2_048)).Decode(&input); err != nil ||
		strings.TrimSpace(input.Username) == "" || input.Password == "" ||
		len(input.Username) > 128 || len(input.Password) > 1_024 {
		return fault.InvalidRequest
	}
	body, err := json.Marshal(input)
	if err != nil {
		return fault.ServerUnavailable
	}
	defer clear(body)
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, "https://"+astraTestHost+"/api/astra-login", bytes.NewReader(body))
	if err != nil {
		return fault.ServerUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 45 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	response, err := client.Do(req)
	if err != nil {
		return fault.ServerUnavailable
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusUnauthorized:
		return fault.InvalidCredentials
	case http.StatusTooManyRequests:
		return fault.RateLimited
	case http.StatusOK:
	default:
		return fault.ServerUnavailable
	}
	var result struct {
		GithubToken string    `json:"githubToken"`
		Session     string    `json:"session"`
		ExpiresAt   time.Time `json:"expiresAt"`
	}
	if json.NewDecoder(io.LimitReader(response.Body, 65_536)).Decode(&result) != nil ||
		result.GithubToken == "" || result.Session == "" || !result.ExpiresAt.After(time.Now()) {
		return fault.ServerUnavailable
	}
	a.astra.mu.Lock()
	a.astra.githubToken = result.GithubToken
	a.astra.session = result.Session
	a.astra.expires = result.ExpiresAt
	a.astra.mu.Unlock()
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// astraPublishShare uploads one IPA and opens a draft for the catalog card.
func (a *Server) astraPublishShare(r *http.Request, v visit) (wire.FileExport, error) {
	var result wire.FileExport
	if !a.astraLocal(r) {
		return result, fault.NotFound
	}
	githubToken := strings.TrimSpace(os.Getenv("ASTRA_GITHUB_TOKEN"))
	publishToken := strings.TrimSpace(os.Getenv("ASTRA_PUBLISH_TOKEN"))
	if os.Getenv("ASTRA_TEST_MODE") == "1" {
		a.astra.mu.Lock()
		if time.Now().Before(a.astra.expires) {
			githubToken, publishToken = a.astra.githubToken, a.astra.session
		} else {
			a.astra.githubToken, a.astra.session = "", ""
		}
		a.astra.mu.Unlock()
	}
	if githubToken == "" || publishToken == "" {
		return result, fault.SignInRequired
	}
	id := r.PathValue("id")
	tag := strings.TrimSpace(r.URL.Query().Get("tag"))
	slug := strings.TrimSpace(r.URL.Query().Get("slug"))
	if !wire.Uuid(id) || tag == "" || len(tag) > 200 || tag == "." || tag == ".." ||
		slug == "" || len(slug) > 120 || strings.Trim(slug, "abcdefghijklmnopqrstuvwxyz0123456789_-") != "" {
		return result, fault.InvalidRequest
	}
	if _, err := a.db.Share(r.Context(), v.actor.Scope(), id); err != nil {
		return result, err
	}
	files, err := a.db.HostedFiles(r.Context(), id)
	if err != nil {
		return result, err
	}
	if len(files) != 1 {
		return result, fault.InvalidSelection
	}
	item := files[0]
	if item.Size <= 0 || item.Size >= astraMaxSize {
		return result, fault.FileTooLarge
	}
	path := a.db.PackagePath(item.Id)
	file, err := os.Open(path)
	if err != nil {
		return result, fault.MissingPackage
	}
	defer file.Close()
	info, err := ipa.Inspect(path)
	if err != nil || info.Bundle == "" || info.Version == "" {
		return result, fault.InvalidIpa
	}
	displayVersion := info.DisplayVersion
	if displayVersion == "" {
		displayVersion = info.Version
	}
	asset, err := sendAstraFile(r.Context(), githubToken, tag, slug+"-"+item.Id+".ipa", file, item.Size, true, tag == slug && os.Getenv("ASTRA_TEST_MODE") != "1")
	if err != nil {
		return result, err
	}
	result.Url, err = prepareAstraCard(r.Context(), publishToken, slug, info.Bundle, info.Version, displayVersion, asset)
	return result, err
}

func prepareAstraCard(ctx context.Context, token, slug, bundle, version, displayVersion, asset string) (string, error) {
	client := &http.Client{
		Timeout: 45 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	body, err := json.Marshal(map[string]string{
		"slug": slug, "bundleId": bundle, "version": version,
		"displayVersion": displayVersion, "ipaUrl": asset,
	})
	if err != nil {
		return "", fault.ServerUnavailable
	}
	host := astraHost
	if os.Getenv("ASTRA_TEST_MODE") == "1" {
		host = astraTestHost
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+host+"/api/astra-handoff", bytes.NewReader(body))
	if err != nil {
		return "", fault.ServerUnavailable
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return "", fault.ServerUnavailable
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusConflict {
		return "", fault.ActionUnavailable
	}
	var result wire.FileExport
	if response.StatusCode != http.StatusOK ||
		json.NewDecoder(io.LimitReader(response.Body, 65_536)).Decode(&result) != nil {
		return "", fault.ServerUnavailable
	}
	destination, err := url.Parse(result.Url)
	if err != nil || destination.Scheme != "https" || destination.Host != host ||
		destination.User != nil || destination.Path != "/astra-handoff" || !strings.HasPrefix(destination.Fragment, "draft=") {
		return "", fault.ServerUnavailable
	}
	return result.Url, nil
}
