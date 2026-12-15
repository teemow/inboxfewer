package oauth

import (
	"encoding/json"
	"fmt"
	"strings"

	oauthserver "github.com/giantswarm/mcp-oauth/server"
)

// ClientIDMetadataDocument is a Client ID Metadata Document (MCP 2025-11-25,
// draft-ietf-oauth-client-id-metadata-document) in mcp-oauth's form.
type ClientIDMetadataDocument = oauthserver.ClientMetadata

// ParseClientIDMetadataDocuments reads a JSON array of Client ID Metadata
// Documents, the format of mcp-oauth's
// OAUTH_PRE_REGISTERED_CLIENT_ID_METADATA_DOCUMENTS. Unknown fields are
// ignored, as in a fetched document: a pinned copy of a live document may
// carry any RFC 7591 field. An empty string is no documents. mcp-oauth
// validates each document when the server starts.
func ParseClientIDMetadataDocuments(raw string) ([]ClientIDMetadataDocument, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var documents []ClientIDMetadataDocument
	if err := json.Unmarshal([]byte(raw), &documents); err != nil {
		return nil, fmt.Errorf("client ID metadata documents: %w", err)
	}
	return documents, nil
}
