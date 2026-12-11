# Keycloak event listener

Some of what happens to a person only the realm sees: that they arrived
through an identity provider, that they made an account themselves, that
they were removed. This provider states each of these to the operator's
membership listener, signed, and the operator gives or takes what the
tenant declares for it in the rights store.

It holds a signing key and nothing else. It has no token, calls no API but the
one endpoint it is configured with, and the operator believes nothing from it
beyond what a realm is entitled to say about its own people.

## What triggers a statement

| Keycloak event | Statement |
|---|---|
| user: `LOGIN`, `IDENTITY_PROVIDER_FIRST_LOGIN` through an identity provider | `user.entered`: the provider, and the person's id there (`providerUser`) when the realm holds the link |
| user: `REGISTER` on the registration page (not through a provider) | `user.registered` |
| user: `VERIFY_EMAIL`, the realm's mail answered | `user.confirmed` |
| model: user removed | `user.deleted` |

Statements are sent after the transaction commits, from one background
thread, retried for about a minute.

## Wire format

```
POST <director-url>
X-Gentian-Signature: keyid=<key-id>,t=<unix seconds>,sig=<base64 Ed25519 over "<t>.<body>">

{"id":"<uuid>","time":<ms>,"realm":"shop","type":"user.entered","user":"<user id>","provider":"tenant-team","providerUser":"<id at the provider>"}
{"id":"<uuid>","time":<ms>,"realm":"shop","type":"user.registered","user":"<user id>"}
{"id":"<uuid>","time":<ms>,"realm":"shop","type":"user.confirmed","user":"<user id>"}
{"id":"<uuid>","time":<ms>,"realm":"shop","type":"user.deleted","user":"<user id>"}
```

The operator's side is `internal/membership`; `WireFormatTest` and its
tests hold the two to the same fields.

## Configuration

| Option (`spi-events-listener-gentian-director-…`) | Environment | |
|---|---|---|
| `director-url` | `KC_SPI_EVENTS_LISTENER_GENTIAN_DIRECTOR_DIRECTOR_URL` | the director's `/v1/events/keycloak` |
| `key-id` | `KC_SPI_EVENTS_LISTENER_GENTIAN_DIRECTOR_KEY_ID` | the id the director lists the public key under |
| `private-key-file` | `KC_SPI_EVENTS_LISTENER_GENTIAN_DIRECTOR_PRIVATE_KEY_FILE` | PKCS#8 PEM, Ed25519 |

The listener must also be enabled per realm (`eventsListeners` includes
`gentian-director`), with admin events on.

A key pair, and the public half in the form the director takes
(`DIRECTOR_LISTENER_KEYS=<key-id>=<base64>`):

```sh
openssl genpkey -algorithm ed25519 -out listener.pem
openssl pkey -in listener.pem -pubout -outform DER | tail -c 32 | base64
```

## Client logins at their own level

`QuietClientLoginLoggingFactory` takes the id of Keycloak's own `jboss-logging`
listener and replaces it in every realm that lists it, with no change to the
realm. It is the built-in listener, except that a successful `CLIENT_LOGIN` (a
client taking a token for itself: the operator and provider-keycloak, dozens of
times a minute) is written at `client-login-level`, `debug` unless set
(`KC_SPI_EVENTS_LISTENER_JBOSS_LOGGING_CLIENT_LOGIN_LEVEL`). Every other event,
and a failed client login, keeps the built-in's levels and line.

## Build

```sh
mvn package        # target/gentian-keycloak-event-listener.jar
```

`keycloak.version` in `pom.xml` must match the Keycloak the platform runs
(`keycloakx.image.tag` in `kernel/services/keycloak-idp/manifests/values.yaml`): the
SPIs it implements are internal and move between minor releases too (the
admin permission classes the activation link uses changed package between
26.0 and 26.8). Bump both together and build before pushing.

The image is tagged `src-<hash>` by its tracked files
(`scripts/tools/listener-tag.sh`), and the identity appset names that tag
(`kernel/appsets/raw/09-identity.yaml`). Any change in this directory changes
the tag: run `make lint-listener-tag` and write the line it prints. CI builds
an image once per tag, and a build that leaves this directory alone does not
restart Keycloak.

## The registration form's proof-of-work check

The jar also carries `gentian-pow-captcha` (`io.gentianos.keycloak.captcha`),
a form action for the registration page of a tenant people sign up to
(`spec.signUp.enabled`; the tenant Composition puts it on the realm's own
registration flow). It asks the browser for a second of arithmetic -- a nonce
whose SHA-256 with the page's salt begins with 18 zero bits -- in place of
Keycloak's reCAPTCHA, which sends every visitor to Google. The challenge
lives on the authentication session and is spent on the first answer, so it
serves the registration it was made for and no other. The browser's half is
the login theme's `js/pow-captcha.js`; `PowChallengeTest` holds the two
halves to the same arithmetic.


## The registration form's consents

`gentian-consents` (`io.gentianos.keycloak.consents`) is a form action on the
same registration flow, there only when the tenant names consents
(`spec.signUp.consents`). Its execution's config holds them as JSON
(`consents`: `[{"id","version","text":{"en":...}}]`), written by the tenant
Composition. The page shows one checkbox per consent with the text of its
language (the theme's `register.ftl`); the form is refused unless every one is
ticked; the account gets `gentianConsent.<id>` = `<version>@<time>`. An entry
whose id or version is not what the platform writes is left out
(`ConsentsTest`).

## Sign-up with the address alone

`gentian-password-by-link` (`io.gentianos.keycloak.passwordbylink`) takes the
place of Keycloak's password step on the registration flow of a tenant with
`spec.signUp.passwordByLink`: the account is made without a password and given
*update password* and the required action `gentian-sign-in-after-link`.
The realm's verification mail then confirms the address, sets the password
and, through that last action, ends as a sign-in to the application instead
of Keycloak's "account updated" page, which is where a link opened in another
browser stops. The action removes the action token's
`END_AFTER_REQUIRED_ACTIONS` note and itself, and asks nothing.

The same action ends the link the registrar hands a component for an account
it made (`spec.accountCommissioners`): the activation endpoint
(`gentian-activation`) accepts it beside *update password*. It is a one-time
action, so Keycloak takes a link that names it as used once its flow has
finished: such a link works once, where an "execute actions" link otherwise
works until it expires.

## A client bound to a request parameter

`io.gentianos.keycloak.binding` holds two providers for a client whose one
registration serves many places, each with its own callback address computed
from a parameter of the authorization request
(`requires.services.identity.oidc.requestParameter`; docs/guides/app-customization.md).
Both read the binding from the client's attributes, which the operator
writes when it renders the app, and from nowhere else (`RequestBinding`):

| Attribute | |
|---|---|
| `gentianos.io/request-bound-redirect` | `true`: what the realm's client policy matches |
| `gentianos.io/request-parameter` | the parameter, e.g. `tenant_url` |
| `gentianos.io/request-parameter-pattern` | what the value must be, matched as a whole |
| `gentianos.io/request-parameter-redirect-uri` | the one address, `${group}` filled from the match |

- `gentian-request-bound-redirect`, a client-policy executor: refuses an
  authorization request (`invalid_request`, an error page) unless the parameter
  is there once and matches, and `redirect_uri` is the address computed from
  it. The client is registered with `https://*`; this is what narrows it. The
  tenant Composition puts it in one profile and one policy per realm.
- `gentian-request-parameter-mapper`, a protocol mapper: puts the value in a
  claim at the exchange of a code, when that exchange's `redirect_uri` is the
  address computed from the value, and in no other token.

A value is matched against at most 512 characters, with a bound on the work
(`BoundedChars`): the pattern is a profile's, the value whoever sends the
request's. Anything missing or unreadable refuses the request and maps no claim.

## Device passwords

`io.gentianos.keycloak.devicepassword` keeps a person's device passwords as
credentials of type `gentian-device-password`, beside their password and
second factor. A device password lets a calendar, contact or file program
that knows only a username and a password reach the tenant's door
(`sync.<tenant domain>`); see `docs/concepts/bridges.md`.

| Part | Id | What it does |
|---|---|---|
| Endpoint | `gentian-device-passwords` | `POST /realms/<realm>/gentian-device-passwords/users/<id>` with `{"name", "ways"}` makes one and returns it once. Keycloak's admin permissions decide: managing the user is required. The admin API lists (`GET users/<id>/credentials`, never the secret) and removes (`DELETE users/<id>/credentials/<id>`) them. |
| Authenticator | `gentian-device-password` | The only step of the door's device client's direct grant flow: checks a username or email and a device password, refuses an idle one, records the use, and puts the password's ways on the session (note `gentian.device_password.ways`). |
| Event listener | `gentian-device-passwords` | Removes all of a person's device passwords when their password is changed or reset, or an administrator signs them out of every session. Listed per realm, with admin events on. |

A device password is five groups of five characters; the first group names
it among the person's own, the other twenty are a random secret of about 99
bits, kept as a SHA-256 digest bound to the person and the name. A password
unused for longer than the realm's offline session idle timeout is refused.
A wrong one does not count towards Keycloak's lockout of the person.

## Linking at sign-in

The event listener `gentian-home-links`, listed per realm, links a person who
signs in (`LOGIN`) to an app to the vouching entries the app's own sign-in
client names: the link the registrar's link route makes, made here with nobody
asked. Two marks the platform writes decide it:

| Where | Mark |
|---|---|
| the app's own sign-in client | attribute `gentianos.io/link-to`: the entries, comma-separated. `vouch-<profile>` for an app that calls a home as the person, `vouch-homesync` for an app that declares `homeSync` |
| the identity provider `vouch-<profile>` | config `gentianos.io/link-at-sign-in: "true"`, while the component has a home to use |

Only vouching entries are linked, only while they carry the mark, and not for
a disabled person. A person already linked is left as they are.

## A partner's person at their first arrival

The authenticator `gentian-partner-account` is the one step of the
first-broker-login flow of a partner accepted with `accounts: create`
(`gentian-partner-account`, declared per realm that has such a partner). It
makes the account of a person who arrives through the partner for the first
time and asks them nothing:

| | |
|---|---|
| user name | `<provider alias>.<subject at the provider>`, in lower case |
| address, first and last name | none: the partner's realm sends none, and the person is not asked |
| attributes | what the provider's mappers set, without address and name |

Keycloak's own step (`idp-create-user-if-unique`) names an account by its
address in a realm with sign-up; without one it starts the flow again behind
the profile form.

Nothing is linked by it. Where an account of that name exists and the
arriving person is not linked to it, the arrival is refused. A person who has
an account in the realm links their arrival to it signed in to it
(`kc_action=idp_link:<provider alias>`).
