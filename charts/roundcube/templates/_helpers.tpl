{{- define "roundcube.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "roundcube.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name (include "roundcube.name" .) | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}

{{- define "roundcube.labels" -}}
app.kubernetes.io/name: {{ include "roundcube.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{- define "roundcube.selectorLabels" -}}
app.kubernetes.io/name: {{ include "roundcube.name" . }}
{{- end }}

{{/*
A value as a PHP single-quoted string: backslash and quote are the only two
characters such a string reads specially.
*/}}
{{- define "roundcube.php" -}}
'{{ . | toString | replace "\\" "\\\\" | replace "'" "\\'" }}'
{{- end }}

{{/*
A mail server's address in Roundcube's form: ssl:// is TLS from the first
byte, tls:// is STARTTLS. The port decides which.
*/}}
{{- define "roundcube.mailHost" -}}
{{- $port := int .port -}}
{{- if or (eq $port 993) (eq $port 465) -}}
ssl://{{ .host }}:{{ $port }}
{{- else -}}
tls://{{ .host }}:{{ $port }}
{{- end -}}
{{- end }}

{{/*
Roundcube's configuration, included last by the image's entrypoint (it
includes every /var/roundcube/config/*.php after its own), so what is said
here is what holds.
*/}}
{{- define "roundcube.config" -}}
{{- if lt (len .Values.sessionKey) 32 }}
{{- fail "sessionKey is required and has at least 32 characters" }}
{{- end -}}
{{- if not .Values.appUrl }}
{{- fail "appUrl is required: the public address, https://<host>" }}
{{- end -}}
<?php
// The database. User and password are percent-encoded: Roundcube decodes
// them, and a password may hold any character.
$config['db_dsnw'] = {{ include "roundcube.php" (printf "pgsql://%s:%s@%s:%v/%s" (urlquery .Values.database.user) (urlquery .Values.database.password) .Values.database.host .Values.database.port .Values.database.name) }};

// What a session keeps is encrypted with this key: the person's tokens.
$config['des_key'] = {{ include "roundcube.php" (trunc 32 .Values.sessionKey) }};
$config['cipher_method'] = 'AES-256-CBC';
$config['session_lifetime'] = {{ int .Values.sessionLifetime }};

// The front door ends TLS and listens on another port than the pod, so
// Roundcube is told its address: every full link, the sign-in's return
// address among them, is built from it and not from the request.
$config['request_url'] = {{ include "roundcube.php" (trimSuffix "/" .Values.appUrl) }};
$config['use_https'] = true;
$config['product_name'] = {{ include "roundcube.php" .Values.productName }};
$config['log_driver'] = 'stdout';
$config['support_url'] = '';

// The mail server. %u and %p are the session's own: the person's address and
// their access token, which Roundcube presents as OAUTHBEARER or XOAUTH2.
$config['imap_host'] = {{ include "roundcube.php" (include "roundcube.mailHost" .Values.imap) }};
$config['smtp_host'] = {{ include "roundcube.php" (include "roundcube.mailHost" .Values.smtp) }};
$config['smtp_user'] = '%u';
$config['smtp_pass'] = '%p';

// Sign-in: the realm, and nothing else.
$config['oauth_provider'] = 'generic';
$config['oauth_provider_name'] = {{ include "roundcube.php" .Values.oidc.providerName }};
$config['oauth_client_id'] = {{ include "roundcube.php" .Values.oidc.clientId }};
$config['oauth_client_secret'] = {{ include "roundcube.php" .Values.oidc.clientSecret }};
$config['oauth_config_uri'] = {{ include "roundcube.php" (printf "%s/.well-known/openid-configuration" (trimSuffix "/" .Values.oidc.issuer)) }};
$config['oauth_scope'] = {{ include "roundcube.php" .Values.oidc.scope }};
$config['oauth_identity_fields'] = ['email'];
$config['oauth_login_redirect'] = true;
$config['oauth_verify_peer'] = true;

// A person writes as themselves: more than one identity (a signature each),
// none with another address. The mail server refuses a sender that is not
// the person signed in.
$config['identities_level'] = 1;

// Remote content is asked for, message by message.
$config['show_images'] = 0;
{{- if .Values.lockRemoteContent }}
$config['dont_override'] = ['show_images'];
{{- end }}

{{- if and .Values.home.url .Values.home.scope }}

// The contacts home is the address book: RCMCardDAV shows what the home
// names for the person (its own settings are in the image), and
// gentian_home_contacts gets it the home's token. Roundcube's own address
// book and the two it collects addresses into are off, so contacts are kept
// in one place. RCMCardDAV adds its address books to the completion itself.
$config['plugins'] = array_values(array_unique(array_merge((array) ($config['plugins'] ?? []), ['carddav', 'gentian_home_contacts'])));
$config['address_book_type'] = '';
$config['collected_recipients'] = false;
$config['collected_senders'] = false;
$config['autocomplete_addressbooks'] = [];
{{- end }}

// The spelling check stays the image's: pspell, inside the pod. Roundcube's
// other engine sends the text to a service on the internet.
$config['spellcheck_engine'] = 'pspell';
{{- end }}
