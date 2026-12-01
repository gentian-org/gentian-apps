<?php

// RCMCardDAV, set for one thing: the address books of the tenant's contacts
// home, for the person signed in. Nobody adds an account of their own, and
// the plugin's settings page is not shown.
//
// The home's address is the platform's to say (GENTIAN_CONTACTS_HOME_URL,
// from the chart). The address books are asked of the home from there
// (current-user-principal), never assumed. '%b' is the bearer token, and the
// plugin gentian_home_contacts supplies it: a token valid at the home and
// nowhere else. What RCMCardDAV keeps in the database is that placeholder.

$prefs['_GLOBAL']['fixed'] = true;
$prefs['_GLOBAL']['hide_preferences'] = true;
// A picture a contact names by address would be fetched by the server.
$prefs['_GLOBAL']['download_photos'] = false;
$prefs['_GLOBAL']['loglevel'] = \Psr\Log\LogLevel::WARNING;
$prefs['_GLOBAL']['loglevel_http'] = \Psr\Log\LogLevel::ERROR;

$gentianContactsHome = (string) getenv('GENTIAN_CONTACTS_HOME_URL');
if ($gentianContactsHome !== '') {
    // New contacts go to the home.
    $prefs['_GLOBAL']['default_addressbook'] = ['preset' => 'home'];

    $prefs['home'] = [
        'accountname' => 'Contacts',
        'username' => '%u',
        'password' => '%b',
        'discovery_url' => $gentianContactsHome,
        // The home is asked again for its address books once a day.
        'rediscover_time' => '24:00:00',
        'hide' => true,
        'name' => '%N',
        'active' => true,
        'readonly' => false,
        // Looked at again when a person opens it and it is older than this.
        'refresh_time' => '00:05:00',
        'fixed' => ['username', 'password', 'discovery_url', 'rediscover_time', 'name', 'active', 'refresh_time'],
    ];
}
