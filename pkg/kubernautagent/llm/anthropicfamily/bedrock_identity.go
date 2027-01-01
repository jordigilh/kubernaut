/*
Copyright 2026 Kubernaut Contributors.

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

package anthropicfamily

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials/endpointcreds"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	pkgconfig "github.com/jordigilh/kubernaut/pkg/kubernautagent/config"
)

const (
	podURIEnv  = "AWS_CONTAINER_CREDENTIALS_FULL_URI"
	podFileEnv = "AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE"
	roleARNEnv = "AWS_ROLE_ARN"
	webFileEnv = "AWS_WEB_IDENTITY_TOKEN_FILE"
)

// ValidateBedrockIdentity checks admission-time injection without fetching
// credentials or reading a token. Reload calls it before swapping the base.
func ValidateBedrockIdentity(mode string) error {
	_, _, err := workloadSource(mode)
	return err
}

func workloadSource(mode string) (source, tokenFile string, err error) {
	var sourceVar, tokenVar string
	switch mode {
	case pkgconfig.BedrockAuthPodIdentity:
		sourceVar, tokenVar = podURIEnv, podFileEnv
	case pkgconfig.BedrockAuthIRSA:
		sourceVar, tokenVar = roleARNEnv, webFileEnv
	default:
		return "", "", fmt.Errorf("bedrock Claude requires bedrockAuth: podIdentity or irsa")
	}

	// The Anthropic adapter prefers a bearer token even with an explicit
	// SigV4 provider. Reject it alongside all other competing sources.
	for _, name := range []string{
		"AWS_BEARER_TOKEN_BEDROCK", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN",
		"AWS_ACCESS_KEY", "AWS_SECRET_KEY", "AWS_SECURITY_TOKEN", "AWS_ROLE_SESSION_NAME",
		"AWS_CONTAINER_AUTHORIZATION_TOKEN", "AWS_CONTAINER_CREDENTIALS_RELATIVE_URI",
		"AWS_PROFILE", "AWS_DEFAULT_PROFILE", "AWS_CONFIG_FILE", "AWS_SHARED_CREDENTIALS_FILE",
		"AWS_ENDPOINT_URL", "AWS_ENDPOINT_URL_STS", "AWS_ENDPOINT_URL_BEDROCK",
		"AWS_ENDPOINT_URL_BEDROCK_RUNTIME", "AWS_CA_BUNDLE", podURIEnv, podFileEnv, roleARNEnv, webFileEnv,
	} {
		if name != sourceVar && name != tokenVar && os.Getenv(name) != "" {
			return "", "", fmt.Errorf("bedrock %s requires removing %s from the agent environment", mode, name)
		}
	}
	source, tokenFile = os.Getenv(sourceVar), os.Getenv(tokenVar)
	if strings.TrimSpace(source) == "" {
		return "", "", fmt.Errorf("bedrock %s requires %s", mode, sourceVar)
	}
	if sourceVar == podURIEnv && source != "http://169.254.170.23/v1/credentials" && source != "http://[fd00:ec2::23]/v1/credentials" {
		return "", "", fmt.Errorf("bedrock %s requires the EKS Pod Identity Agent address in %s", mode, sourceVar)
	}
	if info, statErr := os.Stat(tokenFile); statErr != nil || !info.Mode().IsRegular() {
		return "", "", fmt.Errorf("bedrock %s requires a mounted token file in %s", mode, tokenVar)
	}
	return source, tokenFile, nil
}

func bedrockCredentials(mode, region string) (aws.CredentialsProvider, error) {
	source, tokenFile, err := workloadSource(mode)
	if err != nil {
		return nil, err
	}
	// Never forward the model's custom headers, transport or a redirected
	// token to the credential service.
	client := &http.Client{
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	projected := stscreds.IdentityTokenFile(tokenFile)
	if mode == pkgconfig.BedrockAuthIRSA {
		regional := sts.NewFromConfig(aws.Config{Region: region, HTTPClient: client})
		return stscreds.NewWebIdentityRoleProvider(regional, source, projected), nil
	}

	client.Transport = podIdentityTransport(http.DefaultTransport)
	return endpointcreds.New(source, func(o *endpointcreds.Options) {
		o.HTTPClient = client
		o.AuthorizationTokenProvider = endpointcreds.TokenProviderFunc(func() (string, error) {
			token, err := projected.GetIdentityToken()
			return string(token), err
		})
	}), nil
}

// Keep the projected Pod Identity token on the node even when HTTP_PROXY
// is configured for outbound inference.
func podIdentityTransport(base http.RoundTripper) *http.Transport {
	if transport, ok := base.(*http.Transport); ok {
		direct := transport.Clone()
		direct.Proxy = nil
		return direct
	}
	// A nil client transport would send the token through the wrapper.
	return &http.Transport{DisableKeepAlives: true}
}
