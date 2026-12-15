package oauth

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseClientIDMetadataDocuments(t *testing.T) {
	t.Run("empty is no documents", func(t *testing.T) {
		for _, raw := range []string{"", "  \n"} {
			documents, err := ParseClientIDMetadataDocuments(raw)
			require.NoError(t, err)
			assert.Nil(t, documents)
		}
	})

	t.Run("a live document with fields mcp-oauth does not know", func(t *testing.T) {
		documents, err := ParseClientIDMetadataDocuments(`[{
			"client_id": "https://muster.internal.example.com/.well-known/oauth-client.json",
			"client_name": "Muster MCP Aggregator",
			"redirect_uris": ["https://muster.internal.example.com/oauth/proxy/callback"],
			"grant_types": ["authorization_code", "refresh_token"],
			"response_types": ["code"],
			"token_endpoint_auth_method": "none",
			"scope": "openid email",
			"software_id": "giantswarm-muster",
			"application_type": "web"
		}]`)
		require.NoError(t, err)
		require.Len(t, documents, 1)
		assert.Equal(t, "https://muster.internal.example.com/.well-known/oauth-client.json", documents[0].ClientID)
		assert.Equal(t, []string{"https://muster.internal.example.com/oauth/proxy/callback"}, documents[0].RedirectURIs)
		assert.Equal(t, "none", documents[0].TokenEndpointAuthMethod)
		assert.Equal(t, "openid email", documents[0].Scope)
	})

	t.Run("not a JSON array", func(t *testing.T) {
		_, err := ParseClientIDMetadataDocuments(`{"client_id": "https://example.com/client.json"}`)
		assert.Error(t, err)
	})
}
