package security

// Test-only accessor for the JSON walk's derived credential vocabulary
// (redact_test.go is an external test package).
func CredentialJSONKeysForTest() []string {
	keys := make([]string, 0, len(credentialJSONKeys))
	for k := range credentialJSONKeys {
		keys = append(keys, k)
	}
	return keys
}
