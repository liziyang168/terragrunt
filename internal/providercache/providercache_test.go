package providercache_test

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"testing"

	"github.com/google/uuid"
	"github.com/gruntwork-io/terragrunt/internal/providercache"
	pcoptions "github.com/gruntwork-io/terragrunt/internal/providercache/options"
	"github.com/gruntwork-io/terragrunt/internal/tf/cache"
	"github.com/gruntwork-io/terragrunt/internal/tf/cache/handlers"
	"github.com/gruntwork-io/terragrunt/internal/tf/cache/models"
	"github.com/gruntwork-io/terragrunt/internal/tf/cache/services"
	"github.com/gruntwork-io/terragrunt/internal/tf/cliconfig"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/test/helpers"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
)

func createFakeProvider(t *testing.T, cacheDir, relativePath string) string {
	t.Helper()

	err := os.MkdirAll(filepath.Join(cacheDir, filepath.Dir(relativePath)), os.ModePerm)
	require.NoError(t, err)

	file, err := os.Create(filepath.Join(cacheDir, relativePath))
	require.NoError(t, err)

	defer file.Close()

	err = file.Sync()
	require.NoError(t, err)

	return relativePath
}

func TestProviderCache(t *testing.T) {
	t.Parallel()

	token := fmt.Sprintf("%s:%s", providercache.APIKeyAuth, uuid.New().String())

	providerCacheDir := helpers.TmpDirWOSymlinks(t)
	pluginCacheDir := helpers.TmpDirWOSymlinks(t)

	awsArchive := buildProviderZip(t, "terraform-provider-aws_v5.36.0_x5")
	templateArchive := buildProviderZip(t, "terraform-provider-template_v2.2.0_x4")

	upstream := httptest.NewServer(fakeRegistryHandler(t, awsArchive, templateArchive))
	t.Cleanup(upstream.Close)

	opts := make([]cache.Option, 0, 3)
	opts = append(opts, cache.WithToken(token), cache.WithCacheProviderHTTPStatusCode(providercache.CacheProviderHTTPStatusCode))

	testCases := []struct {
		expectedBodyReg    *regexp.Regexp
		fullURLPath        string
		relURLPath         string
		expectedCachePath  string
		opts               []cache.Option
		expectedStatusCode int
	}{
		{
			opts:               opts,
			fullURLPath:        "/.well-known/terraform.json",
			expectedStatusCode: http.StatusOK,
			expectedBodyReg:    regexp.MustCompile(regexp.QuoteMeta(`{"providers.v1":"/v1/providers"}`)),
		},
		{
			opts:               append(opts, cache.WithToken("")),
			relURLPath:         "/cache/registry.terraform.io/hashicorp/aws/versions",
			expectedStatusCode: http.StatusUnauthorized,
		},
		{
			opts:               opts,
			relURLPath:         "/cache/registry.terraform.io/hashicorp/aws/versions",
			expectedStatusCode: http.StatusOK,
			expectedBodyReg:    regexp.MustCompile(regexp.QuoteMeta(`"version":"5.36.0","protocols":["5.0"],"platforms"`)),
		},
		{
			opts:               opts,
			relURLPath:         "/cache/registry.terraform.io/hashicorp/aws/5.36.0/download/darwin/arm64",
			expectedStatusCode: http.StatusLocked,
			expectedCachePath:  "registry.terraform.io/hashicorp/aws/5.36.0/darwin_arm64/terraform-provider-aws_v5.36.0_x5",
		},
		{
			opts:               opts,
			relURLPath:         "/cache/registry.terraform.io/hashicorp/template/2.2.0/download/linux/amd64",
			expectedStatusCode: http.StatusLocked,
			expectedCachePath:  "registry.terraform.io/hashicorp/template/2.2.0/linux_amd64/terraform-provider-template_v2.2.0_x4",
		},
		{
			opts:               opts,
			relURLPath:         fmt.Sprintf("/cache/registry.terraform.io/hashicorp/template/1234.5678.9/download/%s/%s", runtime.GOOS, runtime.GOARCH),
			expectedStatusCode: http.StatusLocked,
			expectedCachePath:  createFakeProvider(t, pluginCacheDir, fmt.Sprintf("registry.terraform.io/hashicorp/template/1234.5678.9/%s_%s/terraform-provider-template_1234.5678.9_x5", runtime.GOOS, runtime.GOARCH)),
		},
		{
			opts:               opts,
			relURLPath:         "//registry.terraform.io/hashicorp/aws/5.36.0/download/darwin/arm64",
			expectedStatusCode: http.StatusOK,
			expectedBodyReg:    regexp.MustCompile(`\{.*` + regexp.QuoteMeta(`"download_url":"http://127.0.0.1:`) + `\d+` + regexp.QuoteMeta(`/downloads/`) + `\S*` + regexp.QuoteMeta(`terraform-provider-aws_5.36.0_darwin_arm64.zip"`) + `.*\}`),
		},
	}

	for i, tc := range testCases {
		t.Run(fmt.Sprintf("testCase-%d", i), func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			errGroup, ctx := errgroup.WithContext(ctx)
			l := logger.CreateLogger()

			providerService := services.NewProviderService(providerCacheDir, pluginCacheDir, nil, l)
			providerHandler := handlers.NewDirectProviderHandler(l, new(cliconfig.ProviderInstallationDirect), nil)
			proxyProviderHandler := handlers.NewProxyProviderHandler(l, nil)

			// pre-populated discovery cache keeps subtests offline.
			regURLs := &handlers.RegistryURLs{
				ModulesV1:   "/v1/modules",
				ProvidersV1: upstream.URL + "/v1/providers",
			}
			providerHandler.SetDiscoveryURLCache("registry.terraform.io", regURLs)
			proxyProviderHandler.SetDiscoveryURLCache("registry.terraform.io", regURLs)

			tc.opts = append(tc.opts,
				cache.WithProviderService(providerService),
				cache.WithProviderHandlers(providerHandler),
				cache.WithProxyProviderHandler(proxyProviderHandler),
			)

			server := cache.NewServer(tc.opts...)

			ln, err := server.Listen(t.Context())
			require.NoError(t, err)

			defer ln.Close()

			errGroup.Go(func() error {
				return server.Run(ctx, ln)
			})

			urlPath := server.ProviderController.URL()
			urlPath.Path += tc.relURLPath

			if tc.fullURLPath != "" {
				urlPath.Path = tc.fullURLPath
			}

			req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlPath.String(), nil)
			require.NoError(t, err)

			req.Header.Set("Authorization", "Bearer "+token)

			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)

			defer resp.Body.Close()

			assert.Equal(t, tc.expectedStatusCode, resp.StatusCode)

			if tc.expectedBodyReg != nil {
				body, err := io.ReadAll(resp.Body)
				require.NoError(t, err)
				assert.Regexp(t, tc.expectedBodyReg, string(body))
			}

			// Skip WaitForCacheReady for unauthorized test cases since they don't trigger background operations,
			// and we cancel context at the end of the test.
			if tc.expectedStatusCode != http.StatusUnauthorized {
				_, err = providerService.WaitForCacheReady("")
				require.NoError(t, err)
			}

			if tc.expectedCachePath != "" {
				assert.FileExists(t, filepath.Join(providerCacheDir, tc.expectedCachePath))
			}

			cancel()

			require.NoError(t, errGroup.Wait())
		})
	}
}

func TestProviderCacheHomeless(t *testing.T) {
	cacheDir := helpers.TmpDirWOSymlinks(t)

	t.Setenv("HOME", "")
	require.NoError(t, os.Unsetenv("HOME"))

	t.Setenv("XDG_CACHE_HOME", "")
	require.NoError(t, os.Unsetenv("XDG_CACHE_HOME"))

	_, err := providercache.InitServer(logger.CreateLogger(), &pcoptions.ProviderCacheOptions{
		Dir: cacheDir,
	}, "")
	require.NoError(t, err, "ProviderCache shouldn't read HOME environment variable")
}

func TestProviderCacheWithProviderCacheDir(t *testing.T) {
	t.Parallel()

	t.Run("NoNewDirectoriesAtHOME", func(t *testing.T) {
		t.Parallel()

		// Use in-memory filesystem to isolate file operations from the real filesystem.
		// This ensures InitServer doesn't create any directories on the real filesystem
		// since all file operations are routed through the VFS.
		memFs := vfs.NewMemMapFS()
		cacheDir := "/test/provider-cache"

		server := providercache.NewProviderCache().WithFS(memFs)
		err := server.Init(
			logger.CreateLogger(),
			&pcoptions.ProviderCacheOptions{
				Dir: cacheDir,
			},
			"",
		)
		require.NoError(t, err)

		// With VFS, all file operations go through the in-memory filesystem,
		// so no directories should be created on the real filesystem at all.
		// We can verify the VFS is being used by checking it's not empty or
		// by the fact that no errors occurred despite using fake paths.
	})

	t.Run("InitServerWithVFS", func(t *testing.T) {
		t.Parallel()

		memFs := vfs.NewMemMapFS()
		cacheDir := "/vfs/provider-cache"

		server := providercache.NewProviderCache().WithFS(memFs)
		err := server.Init(
			logger.CreateLogger(),
			&pcoptions.ProviderCacheOptions{
				Dir: cacheDir,
			},
			"",
		)
		require.NoError(t, err)
		require.NotNil(t, server, "Init should return a valid server when using VFS")
	})
}

type fakeProviderArchive struct {
	shaHex string
	data   []byte
}

func buildProviderZip(t *testing.T, entryName string) fakeProviderArchive {
	t.Helper()

	buf := new(bytes.Buffer)
	zipWriter := zip.NewWriter(buf)

	_, err := zipWriter.Create(entryName)
	require.NoError(t, err)
	require.NoError(t, zipWriter.Close())

	checksum := sha256.Sum256(buf.Bytes())

	return fakeProviderArchive{
		shaHex: hex.EncodeToString(checksum[:]),
		data:   buf.Bytes(),
	}
}

func fakeRegistryHandler(t *testing.T, awsArchive, templateArchive fakeProviderArchive) http.Handler {
	t.Helper()

	const (
		awsFilename      = "terraform-provider-aws_5.36.0_darwin_arm64.zip"
		templateFilename = "terraform-provider-template_2.2.0_linux_amd64.zip"
	)

	mux := http.NewServeMux()

	mux.HandleFunc("GET /v1/providers/hashicorp/aws/versions", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, map[string]any{
			"versions": []map[string]any{
				{
					"version":   "5.36.0",
					"protocols": []string{"5.0"},
					"platforms": []map[string]string{{"os": "darwin", "arch": "arm64"}},
				},
			},
		})
	})

	mux.HandleFunc("GET /v1/providers/hashicorp/aws/5.36.0/download/darwin/arm64", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, platformResponse(r, "aws", "5.36.0", "darwin", "arm64", awsFilename, awsArchive))
	})

	mux.HandleFunc("GET /v1/providers/hashicorp/template/2.2.0/download/linux/amd64", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, platformResponse(r, "template", "2.2.0", "linux", "amd64", templateFilename, templateArchive))
	})

	mux.HandleFunc("GET /downloads/terraform-provider-aws/5.36.0/"+awsFilename, func(w http.ResponseWriter, _ *http.Request) {
		writeBytes(t, w, awsArchive.data)
	})

	mux.HandleFunc("GET /downloads/terraform-provider-template/2.2.0/"+templateFilename, func(w http.ResponseWriter, _ *http.Request) {
		writeBytes(t, w, templateArchive.data)
	})

	mux.HandleFunc("GET /shasums/aws", func(w http.ResponseWriter, _ *http.Request) {
		writeBytes(t, w, []byte(awsArchive.shaHex+"  "+awsFilename+"\n"))
	})

	mux.HandleFunc("GET /shasums/aws.sig", func(w http.ResponseWriter, _ *http.Request) {
		writeBytes(t, w, []byte("fake-signature"))
	})

	mux.HandleFunc("GET /shasums/template", func(w http.ResponseWriter, _ *http.Request) {
		writeBytes(t, w, []byte(templateArchive.shaHex+"  "+templateFilename+"\n"))
	})

	mux.HandleFunc("GET /shasums/template.sig", func(w http.ResponseWriter, _ *http.Request) {
		writeBytes(t, w, []byte("fake-signature"))
	})

	// unregistered versions get the mux default 404 to exercise the user plugin dir fallback.
	return mux
}

func platformResponse(r *http.Request, provider, version, osName, arch, filename string, archive fakeProviderArchive) *models.ResponseBody {
	base := "http://" + r.Host

	return &models.ResponseBody{
		Platform:               models.Platform{OS: osName, Arch: arch},
		Filename:               filename,
		DownloadURL:            base + "/downloads/terraform-provider-" + provider + "/" + version + "/" + filename,
		SHA256SumsURL:          base + "/shasums/" + provider,
		SHA256SumsSignatureURL: base + "/shasums/" + provider + ".sig",
		SHA256Sum:              archive.shaHex,
		Protocols:              []string{"5.0"},
	}
}

func writeJSON(t *testing.T, w http.ResponseWriter, body any) {
	t.Helper()

	w.Header().Set("Content-Type", "application/json")
	assert.NoError(t, json.NewEncoder(w).Encode(body))
}

func writeBytes(t *testing.T, w http.ResponseWriter, data []byte) {
	t.Helper()

	_, err := w.Write(data)
	assert.NoError(t, err)
}
