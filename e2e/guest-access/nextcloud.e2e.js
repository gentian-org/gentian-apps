'use strict';

// Nextcloud (the catalog's own image) for people without an account: a guest
// in a Talk call, and a guest who opens a share link, through the profile's
// entry "guests" on the share host.
//
// What stands in for the DMZ is the entry itself, read from the profile: a
// request reaches Nextcloud only on the entry's paths, and the browser's
// cookies reach it only on the entry's signInCookies paths, and then only
// those it names -- as the platform's publishing proxy passes them. So a run
// fails when a guest page needs a path the entry does not publish, or when
// Nextcloud keeps a guest's session in a cookie the entry does not name.
//
//   e2e/guest-access/run.sh

const assert = require('node:assert/strict');
const { execFileSync } = require('node:child_process');
const { test, before, after } = require('node:test');
const oidc = require('../oidc-sign-out/lib/oidc');

const { setup } = oidc;
const PROFILE = oidc.profileOf('profiles/nextcloud/base/base-ce');
const VALUES = PROFILE.spec.package.extraValues;
const IMAGE = process.env.E2E_NEXTCLOUD_IMAGE || `${VALUES.image.registry}/${VALUES.image.repository}:${VALUES.image.tag}`;
const GUESTS = PROFILE.spec.expose.find((e) => e.name === 'guests');
const WEB = PROFILE.spec.expose.find((e) => e.name === 'web');
const SHARE_HOST = `${GUESTS.subDomain}.${oidc.DOMAIN}`;
const HOST = VALUES.nextcloud.host;
const APP_PORT = 8080;
const ALICE = { name: 'alice', password: 'Alice-e2e-Pw-0123456789' };
// The apps whose widgets a guest page loads, published on the entry in their
// css and js folders alone.
const WIDGET_APPS = ['calendar', 'collectives', 'deck', 'richdocuments'];
const SHARE_PASSWORD = 'Share-e2e-Pw-0123456789';

const names = { app: 'guest-e2e-nextcloud' };
let appUpstream;
const fixture = {};

const under = (paths, p) => paths.some((prefix) => p === prefix || p.startsWith(prefix + '/'));

function occ(...args) {
    return setup.docker('exec', names.app, 'php', '/var/www/html/occ', ...args);
}

// Alice, on Nextcloud's own host, with her password.
async function asAlice(method, path, { body, headers } = {}) {
    const auth = Buffer.from(`${ALICE.name}:${ALICE.password}`).toString('base64');
    const res = await setup.call(method, `${appUpstream}${path}`, {
        body,
        headers: {
            host: HOST, 'x-forwarded-proto': 'https', authorization: `Basic ${auth}`,
            'ocs-apirequest': 'true', accept: 'application/json', ...headers,
            ...(body ? { 'content-length': Buffer.byteLength(body) } : {}),
        },
    });
    assert.ok(res.status < 300, `${method} ${path}: ${res.status} ${res.body.slice(0, 300)}`);
    return res;
}

before(async () => {
    const trusted = [VALUES.nextcloud.host, ...(VALUES.nextcloud.trustedDomains || [])];
    assert.ok(trusted.includes(SHARE_HOST), `the share host ${SHARE_HOST} is not among Nextcloud's trusted domains`);

    setup.tryDocker('rm', '-f', names.app);
    setup.docker('run', '-d', '--name', names.app, '-p', `127.0.0.1::${APP_PORT}`,
        '-e', 'SQLITE_DATABASE=nextcloud', '-e', 'NEXTCLOUD_ADMIN_USER=admin', '-e', 'NEXTCLOUD_ADMIN_PASSWORD=admin-e2e-Pw-0123456789',
        '-e', `NEXTCLOUD_TRUSTED_DOMAINS=${trusted.join(' ')}`,
        IMAGE);
    appUpstream = `http://127.0.0.1:${setup.publishedPort(names.app, APP_PORT)}`;
    const installed = async () => {
        const res = await setup.call('GET', `${appUpstream}/status.php`, { headers: { host: HOST, 'x-forwarded-proto': 'https' } });
        return res.status === 200 && JSON.parse(res.body).installed === true;
    };
    await setup.waitFor('Nextcloud', installed, 420);

    // The profile's settings file, which the chart puts beside Nextcloud's own.
    execFileSync('docker', ['exec', '-i', names.app, 'sh', '-c', 'cat > /var/www/html/config/gentian-proxy.config.php'],
        { input: VALUES.nextcloud.configs['gentian-proxy.config.php'], stdio: ['pipe', 'pipe', 'pipe'] });
    // Talk, as its add-on installs it: staged in the image, copied and enabled.
    // And the apps whose widgets preview a link to them in a chat, so a guest
    // page loads their scripts and styles as it does in a workspace that has
    // them. Those Nextcloud refuses to enable here, one the image stages for
    // another server version, are left out and named.
    setup.docker('exec', names.app, 'cp', '-a', '/usr/src/gentian-addons/spreed', '/var/www/html/custom_apps/');
    occ('app:enable', 'spreed');
    for (const app of WIDGET_APPS) {
        setup.docker('exec', names.app, 'cp', '-a', `/usr/src/gentian-addons/${app}`, '/var/www/html/custom_apps/');
        try {
            occ('app:enable', app);
        } catch (err) {
            console.log(`# ${app} not enabled: ${String(err.stdout || err.message).trim()}`);
        }
    }

    // What a person makes for guests: a call open to them, a share link, and
    // a share link with a password.
    setup.docker('exec', '-e', `OC_PASS=${ALICE.password}`, names.app, 'php', '/var/www/html/occ', 'user:add', '--password-from-env', ALICE.name);
    await asAlice('PUT', `/remote.php/dav/files/${ALICE.name}/report.md`, { body: 'quarterly report\n', headers: { 'content-type': 'text/markdown' } });
    const share = async (extra) => JSON.parse((await asAlice('POST', '/ocs/v2.php/apps/files_sharing/api/v1/shares?format=json', {
        body: new URLSearchParams({ path: '/report.md', shareType: '3', ...extra }).toString(),
        headers: { 'content-type': 'application/x-www-form-urlencoded' },
    })).body).ocs.data.token;
    fixture.share = await share({});
    fixture.passwordShare = await share({ password: SHARE_PASSWORD });
    fixture.room = JSON.parse((await asAlice('POST', '/ocs/v2.php/apps/spreed/api/v4/room?format=json', {
        body: JSON.stringify({ roomType: 3, roomName: 'Guests' }), headers: { 'content-type': 'application/json' },
    })).body).ocs.data.token;

    // The profile's start hook, as the chart runs it on every start, and a
    // start after it: the session's name is read when PHP loads lib/OC.php.
    execFileSync('docker', ['exec', '-i', names.app, 'bash', '-s'],
        { input: VALUES.nextcloud.hooks['before-starting'], stdio: ['pipe', 'pipe', 'pipe'], timeout: 300000 });
    setup.docker('restart', names.app);
    appUpstream = `http://127.0.0.1:${setup.publishedPort(names.app, APP_PORT)}`;
    await setup.waitFor('Nextcloud after its start hook', installed, 180);
});

after(() => {
    if (process.env.E2E_KEEP) return;
    setup.tryDocker('rm', '-f', names.app);
});

// The DMZ as the entry describes it: only its paths, no credential, and on
// its signInCookies paths only the cookies it names.
function dmz(req) {
    if (!under(GUESTS.paths, req.pathname)) return { respond: { status: 404, headers: {}, body: 'not published' } };
    delete req.headers.authorization;
    const sent = (req.headers.cookie || '').split(';').map((s) => s.trim()).filter(Boolean);
    const passed = under(GUESTS.signInCookies.paths, req.pathname)
        ? sent.filter((pair) => GUESTS.signInCookies.names.includes(pair.slice(0, pair.indexOf('='))))
        : [];
    if (passed.length > 0) req.headers.cookie = passed.join('; ');
    else delete req.headers.cookie;
    return { upstream: appUpstream };
}

function guest() {
    return new oidc.Browser({
        [SHARE_HOST]: dmz,
        [HOST]: () => ({ upstream: appUpstream }),
    });
}

function requestToken(html) {
    const token = /data-requesttoken="([^"]+)"/.exec(html);
    assert.ok(token, 'the page carries no request token');
    return token[1];
}

async function ocs(b, method, path, token, json) {
    return b.request(method, `https://${SHARE_HOST}${path}`, {
        json, headers: { 'ocs-apirequest': 'true', accept: 'application/json', requesttoken: token },
    });
}

test('the entry is consistent: its session and redirect paths are published, and the redirect comes from Nextcloud\'s own entry', () => {
    for (const p of GUESTS.signInCookies.paths) assert.ok(under(GUESTS.paths, p), `cookie path ${p} is not published`);
    for (const p of GUESTS.redirectWithoutSession.paths) assert.ok(under(GUESTS.paths, p), `redirect path ${p} is not published`);
    assert.equal(GUESTS.redirectWithoutSession.from, WEB.name);
    assert.deepEqual(GUESTS.backend, WEB.backend);
});

test('of the apps whose widgets a guest page loads, only their scripts and styles are published', () => {
    for (const app of WIDGET_APPS) {
        const published = GUESTS.paths.filter((p) => p === `/custom_apps/${app}` || p.startsWith(`/custom_apps/${app}/`)).sort();
        assert.deepEqual(published, [`/custom_apps/${app}/css`, `/custom_apps/${app}/js`], `${app}: ${published.join(', ')}`);
        assert.ok(!under(GUESTS.paths, `/index.php/apps/${app}`), `${app}'s endpoints are published`);
        assert.ok(!under(GUESTS.paths, `/apps/${app}`), `${app}'s endpoints are published`);
    }
});

test('every script, style and image a guest page loads from its own host is published', async () => {
    const b = guest();
    for (const page of [`/call/${fixture.room}`, `/s/${fixture.share}`]) {
        const res = await b.navigate(`https://${SHARE_HOST}${page}`);
        assert.equal(res.status, 200, `${page}: ${res.status} after ${b.log.join(' -> ')}`);
        const refs = [...res.body.matchAll(/<(?:script|link|img)\b[^>]*?\b(?:src|href)="([^"]+)"/g)]
            .map((m) => new URL(m[1].replace(/&amp;/g, '&'), `https://${SHARE_HOST}${page}`))
            .filter((u) => u.host === SHARE_HOST);
        assert.ok(refs.length > 5, `${page}: only ${refs.length} references found`);
        const missing = refs.map((u) => u.pathname).filter((p) => !under(GUESTS.paths, p));
        assert.deepEqual(missing, [], `${page} loads paths the entry does not publish`);
        for (const u of refs) {
            const asset = await b.request('GET', u.toString(), { fromHost: SHARE_HOST });
            assert.equal(asset.status, 200, `${page}: ${u.pathname} answered ${asset.status}`);
        }
    }
});

test('a guest joins a call, names themselves and writes in its chat', async () => {
    const b = guest();
    const page = await b.navigate(`https://${SHARE_HOST}/call/${fixture.room}`);
    assert.equal(page.status, 200);
    const token = requestToken(page.body);
    const room = fixture.room;

    let res = await ocs(b, 'POST', `/ocs/v2.php/apps/spreed/api/v4/room/${room}/participants/active`, token, { force: true });
    assert.equal(res.status, 200, `joining: ${res.status} ${res.body.slice(0, 300)}`);
    res = await ocs(b, 'POST', `/ocs/v2.php/apps/spreed/api/v1/guest/${room}/name`, token, { displayName: 'Guest Gina' });
    assert.equal(res.status, 200, `naming: ${res.status} ${res.body.slice(0, 300)}`);
    res = await ocs(b, 'POST', `/ocs/v2.php/apps/spreed/api/v1/chat/${room}`, token, { message: 'hello through the DMZ', actorDisplayName: 'Guest Gina' });
    assert.equal(res.status, 201, `writing: ${res.status} ${res.body.slice(0, 300)}`);
    res = await ocs(b, 'GET', `/ocs/v2.php/apps/spreed/api/v1/chat/${room}?lookIntoFuture=0&limit=20`, token);
    assert.equal(res.status, 200);
    const mine = JSON.parse(res.body).ocs.data.find((m) => m.message === 'hello through the DMZ');
    assert.ok(mine, 'the message is not in the chat');
    assert.equal(mine.actorType, 'guests');
    assert.equal(mine.actorDisplayName, 'Guest Gina');

    // The guest's session is in the cookies the entry names, and in no other:
    // a cookie Nextcloud set under another name would never come back.
    const set = [...new Set(b.jar.filter((c) => c.host === SHARE_HOST).map((c) => c.name))].sort();
    assert.deepEqual(set, [...GUESTS.signInCookies.names].sort());
});

test('a password share opens for a guest who gives its password, and stays open', async () => {
    const b = guest();
    const share = fixture.passwordShare;
    const dav = `https://${SHARE_HOST}/public.php/dav/files/${share}`;
    assert.equal((await b.request('GET', dav)).status, 401);

    const form = await b.navigate(`https://${SHARE_HOST}/s/${share}`);
    assert.equal(form.status, 200);
    assert.match(b.log.join(' '), /\/authenticate\/showshare/);
    const res = await b.request('POST', `https://${SHARE_HOST}/s/${share}/authenticate/showshare`, {
        form: { password: SHARE_PASSWORD, requesttoken: requestToken(form.body) }, fromHost: SHARE_HOST,
    });
    assert.equal(res.status, 303, `${res.status} ${res.body.slice(0, 300)}`);
    const next = new URL(res.headers.location, res.url);
    assert.equal(next.host, SHARE_HOST, `the guest is sent to ${next.host}`);
    assert.equal(next.pathname, `/s/${share}`);

    assert.equal((await b.navigate(next.toString())).status, 200);
    const file = await b.request('GET', dav);
    assert.equal(file.status, 200);
    assert.equal(file.body, 'quarterly report\n');
});

test('Nextcloud gives a guest addresses on the share host, and a person on its own', async () => {
    const share = fixture.passwordShare;
    for (const host of [SHARE_HOST, HOST]) {
        const res = await guest().request('GET', `https://${host}/s/${share}`);
        assert.equal(res.status, 303);
        assert.equal(new URL(res.headers.location, `https://${host}/`).host, host);
    }
});

test('the entry publishes no sign-in, no person\'s files and no administration', async () => {
    const b = guest();
    for (const p of ['/login', '/apps/files/', '/remote.php/dav/files/alice', '/ocs/v2.php/cloud/user', '/index.php/settings/admin', '/cron.php']) {
        assert.equal((await b.request('GET', `https://${SHARE_HOST}${p}`)).status, 404, p);
    }
});
