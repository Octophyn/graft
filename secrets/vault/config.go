package vault

// Config is the "secrets.vault" configuration section.
//
//	secrets:
//	  vault:
//	    address: https://vault.internal:8200
//	    namespace: team-a                 # Vault Enterprise / HCP namespaces
//	    tls_ca_file: /etc/vault/ca.pem     # a private CA (tls_cert_file, tls_key_file: client certificates)
//	    auth:
//	      method: kubernetes               # token, approle, kubernetes or jwt
//	      role: shop
//
// Credentials for the login are never written here as values: a token or
// AppRole secret ID comes from a file the platform mounts (token_file,
// secret_id_file) or from a ${VAR} or ${file://...} reference.
type Config struct {
	// Address is the Vault server, https://host:8200.
	Address string `validate:"required"`
	// Namespace is sent with every request (X-Vault-Namespace).
	Namespace string
	// AllowInsecureHTTP permits an http:// address. Vault then sends secrets
	// and tokens in clear text: for a local development server only.
	AllowInsecureHTTP bool `config:"allow_insecure_http"`
	// The tls_* files: a private CA, a client certificate (mutual TLS) and the
	// name to verify the server against.
	TLSCAFile     string `config:"tls_ca_file"`
	TLSCertFile   string `config:"tls_cert_file"`
	TLSKeyFile    string `config:"tls_key_file"`
	TLSServerName string `config:"tls_server_name"`
	// Auth is how this application logs in.
	Auth AuthConfig
}

// AuthConfig selects and configures the login.
type AuthConfig struct {
	// Method is token, approle, kubernetes or jwt.
	Method string `default:"token" validate:"oneof=token approle kubernetes jwt"`
	// Mount is where the auth method is mounted (default: the method's name).
	Mount string
	// Token and TokenFile (method token): a token, or a file holding one (for
	// example written by Vault Agent; read again at every login).
	Token     string `secret:"true"`
	TokenFile string `config:"token_file"`
	// RoleID and SecretID or SecretIDFile (method approle).
	RoleID       string `config:"role_id"`
	SecretID     string `config:"secret_id" secret:"true"`
	SecretIDFile string `config:"secret_id_file"`
	// Role (methods kubernetes and jwt): the Vault role to log in as.
	Role string
	// JWTFile (methods kubernetes and jwt): the token presented to Vault.
	// Default for kubernetes: the pod's service account token.
	JWTFile string `config:"jwt_file"`
}

const serviceAccountToken = "/var/run/secrets/kubernetes.io/serviceaccount/token"
