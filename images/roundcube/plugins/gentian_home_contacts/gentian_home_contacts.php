<?php

// SPDX-License-Identifier: GPL-3.0-or-later

/**
 * The bearer token for the tenant's contacts home.
 *
 * RCMCardDAV asks, through its hook carddav_bearer_token, which token to send
 * to a CardDAV server. For the preset "home" the answer is a token valid at
 * the contacts home and nowhere else: the realm's standard token exchange
 * (RFC 8693) of the token the front door hands this app with each request,
 * which is the person's, for this app alone and good for a few minutes.
 *
 * So the home is read as the person at the page and only while they are
 * there. No credential of the home is stored: the exchanged token is kept in
 * the person's session, encrypted, until it runs out.
 *
 * Whenever no such token can be had, the answer is "send none". RCMCardDAV
 * would otherwise send Roundcube's own sign-in token, which opens the
 * mailbox and is no other app's to see.
 *
 * What the platform tells:
 *   GENTIAN_CONTACTS_HOME_SCOPE  the scope the realm issues the home's token under
 *   GENTIAN_VOUCHING_DIR         the platform's Secret, as files: VOUCHING_TOKEN_URL,
 *                                VOUCHING_CLIENT_ID, VOUCHING_CLIENT_SECRET
 */
class gentian_home_contacts extends rcube_plugin
{
    public $task = '.*';

    private const PRESET = 'home';
    private const SESSION_KEY = 'gentian_home_contacts';

    public function init()
    {
        $this->add_hook('carddav_bearer_token', [$this, 'bearer_token']);
    }

    /**
     * @param array $args accountname, presetname, discovery_url, token, abort
     */
    public function bearer_token($args)
    {
        // Any other account is not the home's and gets no token of ours;
        // with accounts fixed to the preset there is none.
        if (($args['presetname'] ?? null) !== self::PRESET) {
            $args['abort'] = true;
            return $args;
        }

        try {
            $args['token'] = $this->home_token();
        } catch (Exception $e) {
            rcube::raise_error([
                'code' => 500,
                'message' => 'gentian_home_contacts: ' . $e->getMessage(),
            ], true, false);
            $args['abort'] = true;
        }

        return $args;
    }

    /**
     * The home's token for the person of this request.
     */
    private function home_token(): string
    {
        $rcmail = rcmail::get_instance();
        $scope = (string) getenv('GENTIAN_CONTACTS_HOME_SCOPE');
        if ($scope === '') {
            throw new Exception('the workspace grants no contacts home');
        }

        $edge = $this->edge_token();
        if ($edge === '') {
            throw new Exception('the request carries no token of the front door');
        }

        // Kept by the front door's token: a request with another token, or
        // another scope, gets a token of its own.
        $key = hash('sha256', $scope . "\n" . $edge);
        $kept = $_SESSION[self::SESSION_KEY] ?? null;
        if (is_array($kept) && ($kept['key'] ?? '') === $key && (int) ($kept['expires'] ?? 0) > time()) {
            $token = $rcmail->decrypt((string) $kept['token']);
            if (is_string($token) && $token !== '') {
                return $token;
            }
        }

        [$token, $lifetime] = $this->exchange($edge, $scope);

        // Ended a little early, so a call in flight does not arrive expired.
        if ($lifetime > 30) {
            $_SESSION[self::SESSION_KEY] = [
                'key' => $key,
                'token' => $rcmail->encrypt($token),
                'expires' => time() + $lifetime - 15,
            ];
        }

        return $token;
    }

    /**
     * The token the front door put on this request (exchangeToken on the
     * app's entry): "Authorization: Bearer <token>".
     */
    private function edge_token(): string
    {
        $header = (string) ($_SERVER['HTTP_AUTHORIZATION'] ?? $_SERVER['REDIRECT_HTTP_AUTHORIZATION'] ?? '');
        if ($header === '' && function_exists('apache_request_headers')) {
            foreach ((array) apache_request_headers() as $name => $value) {
                if (strcasecmp((string) $name, 'Authorization') === 0) {
                    $header = (string) $value;
                }
            }
        }

        return preg_match('/^Bearer\s+(\S+)$/i', trim($header), $m) ? $m[1] : '';
    }

    /**
     * One entry of the platform's Secret. Read each time: the platform
     * changes them while the pod runs.
     */
    private function told(string $name): string
    {
        $dir = (string) getenv('GENTIAN_VOUCHING_DIR') ?: '/var/run/gentian/vouching';
        $value = @file_get_contents($dir . '/' . $name);

        return $value === false ? '' : trim($value);
    }

    /**
     * The realm's token exchange: the person's token for this app, for one
     * of the home.
     *
     * @return array{0: string, 1: int} the token and its lifetime in seconds
     */
    private function exchange(string $edge, string $scope): array
    {
        $url = $this->told('VOUCHING_TOKEN_URL');
        $client = $this->told('VOUCHING_CLIENT_ID');
        if ($url === '' || $client === '') {
            throw new Exception('the platform named no client to exchange with');
        }

        // A person's token is sent to the realm and follows nobody's redirect.
        $http = rcmail::get_instance()->get_http_client(['timeout' => 20, 'allow_redirects' => false]);
        try {
            $response = $http->post($url, [
                'http_errors' => false,
                'form_params' => [
                    'grant_type' => 'urn:ietf:params:oauth:grant-type:token-exchange',
                    'client_id' => $client,
                    'client_secret' => $this->told('VOUCHING_CLIENT_SECRET'),
                    'subject_token' => $edge,
                    'subject_token_type' => 'urn:ietf:params:oauth:token-type:access_token',
                    'scope' => $scope,
                ],
            ]);
        } catch (Exception $e) {
            throw new Exception('token exchange: ' . $e->getMessage());
        }

        $status = $response->getStatusCode();
        $answer = json_decode((string) $response->getBody(), true);
        if ($status !== 200) {
            // The realm's words go to the log, not to the page.
            throw new Exception(sprintf(
                'token exchange: %d %s: %s',
                $status,
                is_array($answer) ? (string) ($answer['error'] ?? '') : '',
                is_array($answer) ? (string) ($answer['error_description'] ?? '') : ''
            ));
        }
        if (!is_array($answer) || !is_string($answer['access_token'] ?? null) || $answer['access_token'] === '') {
            throw new Exception('token exchange: an answer with no token');
        }

        return [$answer['access_token'], (int) ($answer['expires_in'] ?? 0)];
    }
}
