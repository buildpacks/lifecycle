package auth

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	ecr "github.com/awslabs/amazon-ecr-credential-helper/ecr-login"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/osscontainertools/docker-credential-acr/pkg/credhelper"
	"github.com/pkg/errors"
)

const EnvRegistryAuth = "CNB_REGISTRY_AUTH"

// EnvRegistryAuthKeychainSkipFormat is the format string for the environment variable that can be used to skip the keychain for a specific vendor.
const EnvRegistryAuthKeychainSkipFormat = "CNB_REGISTRY_AUTH_KEYCHAIN_SKIP_%s"

var (
	amazonKeychain = authn.NewKeychainFromHelper(ecr.NewECRHelper(ecr.WithLogger(io.Discard)))
	azureKeychain  = authn.NewKeychainFromHelper(credhelper.NewACRCredentialsHelper())
)

// DefaultKeychain returns a keychain containing authentication configuration for the given images
// from the following sources, if they exist, in order of precedence:
// the provided environment variable
// the docker config.json file
// credential helpers for Amazon and Azure
func DefaultKeychain(images ...string) (authn.Keychain, error) {
	envKeychain, err := NewEnvKeychain(EnvRegistryAuth)
	if err != nil {
		return nil, err
	}

	keychains := []authn.Keychain{
		envKeychain,
		NewResolvedKeychain(authn.DefaultKeychain, images...),
	}
	if vendorKeychainEnabled("amazon") {
		keychains = append(keychains, NewResolvedKeychain(amazonKeychain, images...))
	}
	if vendorKeychainEnabled("azure") {
		keychains = append(keychains, NewResolvedKeychain(azureKeychain, images...))
	}

	return authn.NewMultiKeychain(
		keychains...,
	), nil
}

func vendorKeychainEnabled(provider string) bool {
	providerUpper := strings.ToUpper(provider)
	return os.Getenv(fmt.Sprintf(EnvRegistryAuthKeychainSkipFormat, providerUpper)) != "true"
}

// NewEnvKeychain returns an authn.Keychain that uses the provided environment variable as a source of credentials.
// The value of the environment variable should be a JSON object that maps OCI registry hostnames to Authorization headers.
func NewEnvKeychain(envVar string) (authn.Keychain, error) {
	authHeaders := map[string]string{}
	rawHeaders, err := ReadEnvVar(envVar)
	if err != nil {
		return nil, errors.Wrap(err, "reading auth env var")
	}

	for reg, header := range rawHeaders {
		authHeaders[convertToHostname(reg)] = header
	}

	return &EnvKeychain{AuthHeaders: authHeaders}, nil
}

// convertToHostname strips URL scheme and path from a registry URL.
// Adapted from https://pkg.go.dev/github.com/moby/moby/registry#ConvertToHostname to avoid importing root daemon dependencies.
func convertToHostname(url string) string {
	stripped := url
	if strings.HasPrefix(stripped, "http://") {
		stripped = strings.TrimPrefix(stripped, "http://")
	} else if strings.HasPrefix(stripped, "https://") {
		stripped = strings.TrimPrefix(stripped, "https://")
	}
	stripped, _, _ = strings.Cut(stripped, "/")
	return stripped
}

// EnvKeychain is an implementation of authn.Keychain that stores credentials as auth headers.
type EnvKeychain struct {
	AuthHeaders map[string]string
}

func (k *EnvKeychain) Resolve(resource authn.Resource) (authn.Authenticator, error) {
	header, ok := k.AuthHeaders[resource.RegistryStr()]
	if ok {
		authConfig, err := authHeaderToConfig(header)
		if err != nil {
			return nil, errors.Wrap(err, "parsing auth header")
		}
		return &providedAuth{config: authConfig}, nil
	}
	return authn.Anonymous, nil
}

var (
	basicAuthRegExp     = regexp.MustCompile("(?i)^basic (.*)$")
	bearerAuthRegExp    = regexp.MustCompile("(?i)^bearer (.*)$")
	identityTokenRegExp = regexp.MustCompile("(?i)^x-identity (.*)$")
)

func authHeaderToConfig(header string) (*authn.AuthConfig, error) {
	if matches := basicAuthRegExp.FindAllStringSubmatch(header, -1); len(matches) != 0 {
		return &authn.AuthConfig{
			Auth: matches[0][1],
		}, nil
	}

	if matches := bearerAuthRegExp.FindAllStringSubmatch(header, -1); len(matches) != 0 {
		return &authn.AuthConfig{
			RegistryToken: matches[0][1],
		}, nil
	}

	if matches := identityTokenRegExp.FindAllStringSubmatch(header, -1); len(matches) != 0 {
		return &authn.AuthConfig{
			IdentityToken: matches[0][1],
		}, nil
	}

	return nil, errors.New("unknown auth type from header")
}

type providedAuth struct {
	config *authn.AuthConfig
}

func (p *providedAuth) Authorization() (*authn.AuthConfig, error) {
	return p.config, nil
}

// NewResolvedKeychain resolves credentials for the given images from the given keychain and returns a new keychain
// that stores the pre-resolved credentials in memory and returns them on demand. This is useful in cases where the
// backing credential store may become inaccessible in the future.
func NewResolvedKeychain(keychain authn.Keychain, images ...string) authn.Keychain {
	return &ResolvedKeychain{
		AuthConfigs: buildAuthConfigs(keychain, images...),
	}
}

func buildAuthConfigs(keychain authn.Keychain, images ...string) map[string]*authn.AuthConfig {
	registryAuths := map[string]*authn.AuthConfig{}
	for _, image := range images {
		reference, authenticator, err := ReferenceForRepoName(keychain, image)
		if err != nil {
			continue
		}
		if authenticator == authn.Anonymous {
			continue
		}
		authConfig, err := authenticator.Authorization()
		if err != nil {
			continue
		}
		if authConfig == nil || *authConfig == (authn.AuthConfig{}) {
			continue
		}
		key := authConfigKey(keychain, reference, authConfig)
		if key == "" {
			continue
		}
		registryAuths[key] = authConfig
	}
	return registryAuths
}

func authConfigKey(keychain authn.Keychain, reference name.Reference, repoAuth *authn.AuthConfig) string {
	repoName := reference.Context().Name()
	regName := reference.Context().Registry.Name()

	// Docker's fileStore.Get strips repo paths when matching a registry hostname and
	// returns an arbitrary matching repo-scoped entry, so check config keys directly
	// for authn.DefaultKeychain to avoid promoting or leaking a repo credential.
	if keychain == authn.DefaultKeychain {
		hasRepoKey, hasRegKey := dockerConfigKeyScopes(repoName, regName)
		if hasRepoKey {
			return repoName
		}
		if hasRegKey {
			return regName
		}
		return ""
	}

	regAuth, err := keychain.Resolve(reference.Context().Registry)
	if err == nil && regAuth != authn.Anonymous {
		regConfig, err := regAuth.Authorization()
		if err == nil && regConfig != nil && *regConfig == *repoAuth {
			return regName
		}
	}
	return repoName
}

func dockerConfigKeyScopes(repoName, regName string) (hasRepoKey, hasRegKey bool) {
	cfgPath := findDockerConfigPath()
	if cfgPath == "" {
		return false, false
	}
	// #nosec G304 G703 -- reading user-configured Docker/Podman auth config path
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		return false, false
	}
	type authEntry struct {
		Username      string `json:"username"`
		Password      string `json:"password"`
		Auth          string `json:"auth"`
		IdentityToken string `json:"identitytoken"`
		RegistryToken string `json:"registrytoken"`
	}
	var parsed struct {
		Auths       map[string]authEntry `json:"auths"`
		CredHelpers map[string]string    `json:"credHelpers"`
		CredsStore  string               `json:"credsStore"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return false, false
	}
	for rawKey, entry := range parsed.Auths {
		if entry == (authEntry{}) {
			continue
		}
		norm := normalizeAuthKey(rawKey)
		if norm == repoName {
			hasRepoKey = true
		}
		if norm == regName {
			hasRegKey = true
		}
	}
	canonicalReg := regName
	if regName == name.DefaultRegistry {
		canonicalReg = authn.DefaultAuthKey
	}
	matchedHelper := false
	if helper, ok := parsed.CredHelpers[canonicalReg]; ok {
		matchedHelper = true
		if helper != "" {
			hasRegKey = true
		}
	} else {
		for rawHelperKey, helper := range parsed.CredHelpers {
			if normalizeAuthKey(rawHelperKey) == regName {
				matchedHelper = true
				if helper != "" {
					hasRegKey = true
				}
			}
		}
	}
	if !matchedHelper && parsed.CredsStore != "" {
		hasRegKey = true
	}
	return hasRepoKey, hasRegKey
}

func normalizeAuthKey(raw string) string {
	s := strings.TrimSpace(raw)
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "https://") {
		s = s[len("https://"):]
	} else if strings.HasPrefix(lower, "http://") {
		s = s[len("http://"):]
	}
	s = strings.TrimRight(s, "/")
	if strings.EqualFold(s, "index.docker.io/v1") {
		return name.DefaultRegistry
	}
	return s
}

func findDockerConfigPath() string {
	home, _ := os.UserHomeDir()
	defaultCfg := ""
	if home != "" {
		defaultCfg = filepath.Join(home, ".docker", "config.json")
	}
	if dir := os.Getenv("DOCKER_CONFIG"); dir != "" {
		if p := filepath.Join(dir, "config.json"); fileExists(p) {
			return p
		}
		// Match go-containerregistry's foundDockerConfig check: when DOCKER_CONFIG
		// is explicitly set but missing config.json, do not fall through if the
		// default Docker config path exists.
		if defaultCfg != "" && fileExists(defaultCfg) {
			return ""
		}
	}
	if defaultCfg != "" && fileExists(defaultCfg) {
		return defaultCfg
	}
	if p := os.Getenv("REGISTRY_AUTH_FILE"); p != "" {
		if cleaned := filepath.Clean(p); fileExists(cleaned) {
			return cleaned
		}
	}
	configDir := os.Getenv("XDG_CONFIG_HOME")
	if configDir == "" && home != "" {
		configDir = filepath.Join(home, ".config")
	}
	if rt := os.Getenv("XDG_RUNTIME_DIR"); rt != "" {
		if p := filepath.Join(rt, "containers", "auth.json"); fileExists(p) {
			return p
		}
	}
	if configDir != "" {
		if p := filepath.Join(configDir, "containers", "auth.json"); fileExists(p) {
			return p
		}
	}
	return ""
}

func fileExists(path string) bool {
	// #nosec G703 -- checking existence of user-configured Docker/Podman auth config path
	fi, err := os.Stat(path)
	return err == nil && !fi.IsDir()
}

// ResolvedKeychain is an implementation of authn.Keychain that stores credentials in memory.
type ResolvedKeychain struct {
	AuthConfigs map[string]*authn.AuthConfig
}

func (k *ResolvedKeychain) Resolve(resource authn.Resource) (authn.Authenticator, error) {
	if authConfig, ok := k.AuthConfigs[resource.String()]; ok {
		return &providedAuth{config: authConfig}, nil
	}
	if authConfig, ok := k.AuthConfigs[resource.RegistryStr()]; ok {
		return &providedAuth{config: authConfig}, nil
	}
	return authn.Anonymous, nil
}

// ReadEnvVar parses an environment variable to produce a map of 'registry url' to 'authorization header'.
//
// Complementary to `BuildEnvVar`.
//
// Example Input:
//
//	{"gcr.io": "Bearer asdf=", "docker.io": "Basic qwerty="}
//
// Example Output:
//
//	gcr.io -> Bearer asdf=
//	docker.io -> Basic qwerty=
func ReadEnvVar(envVar string) (map[string]string, error) {
	authMap := map[string]string{}

	env := os.Getenv(envVar)
	if env != "" {
		err := json.Unmarshal([]byte(env), &authMap)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to parse %s value", envVar)
		}
	}

	return authMap, nil
}

// BuildEnvVar creates the contents to use for authentication environment variable.
//
// Complementary to `ReadEnvVar`.
func BuildEnvVar(keychain authn.Keychain, images ...string) (string, error) {
	registryAuths := buildAuthHeaders(keychain, images...)

	authData, err := json.Marshal(registryAuths)
	if err != nil {
		return "", err
	}
	return string(authData), nil
}

func buildAuthHeaders(keychain authn.Keychain, images ...string) map[string]string {
	registryAuths := map[string]string{}
	for _, image := range images {
		reference, authenticator, err := ReferenceForRepoName(keychain, image)
		if err != nil {
			continue
		}
		if authenticator == authn.Anonymous {
			continue
		}
		authConfig, err := authenticator.Authorization()
		if err != nil {
			continue
		}
		header, err := authConfigToHeader(authConfig)
		if err != nil {
			continue
		}
		registryAuths[reference.Context().Registry.Name()] = header
	}
	return registryAuths
}

// authConfigToHeader accepts an authn.AuthConfig and returns an Authorization header,
// or an error if the config cannot be processed.
// Note that when resolving credentials, the header is simply used to reconstruct the originally provided authn.AuthConfig,
// making it essentially a stringification (the actual value is unimportant as long as it is consistent and contains
// all the necessary information).
func authConfigToHeader(config *authn.AuthConfig) (string, error) {
	if config.Auth != "" {
		return fmt.Sprintf("Basic %s", config.Auth), nil
	}

	if config.RegistryToken != "" {
		return fmt.Sprintf("Bearer %s", config.RegistryToken), nil
	}

	if config.Username != "" && config.Password != "" {
		delimited := fmt.Sprintf("%s:%s", config.Username, config.Password)
		encoded := base64.StdEncoding.EncodeToString([]byte(delimited))
		return fmt.Sprintf("Basic %s", encoded), nil
	}

	if config.IdentityToken != "" {
		// There isn't an Authorization header for identity tokens, but we just need a way to represent the data.
		return fmt.Sprintf("X-Identity %s", config.IdentityToken), nil
	}

	return "", errors.New("failed to find authorization information")
}

// ReferenceForRepoName returns a reference and an authenticator for a given image name and keychain.
func ReferenceForRepoName(keychain authn.Keychain, ref string) (name.Reference, authn.Authenticator, error) {
	var auth authn.Authenticator
	r, err := name.ParseReference(ref, name.WeakValidation)
	if err != nil {
		return nil, nil, err
	}

	auth, err = keychain.Resolve(r.Context())
	if err != nil {
		return nil, nil, err
	}
	return r, auth, nil
}
