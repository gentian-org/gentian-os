---
audience: architect, app-author
type: concept
---

# Branding

Every page the platform serves shows one brand: the concierge, the
identity provider's screens, the desktops, the consoles and the edge's
access-denied page. A provider running the cluster under its own name sets it
once; without it the pages show the platform's own.

## The brand

A cluster-scoped `Branding` named `default`, committed among the cluster's
declarations (`clusters/<cluster>/kernel/claims/branding.yaml`) by the director:
`GET` / `PUT /v1/clusters/{c}/branding`, `can_audit` / `can_configure`.

| Part | Format |
|---|---|
| `identity` | The Web App Manifest's own members: `name`, `shortName`, `description`, `icons` (https URLs, or images as data URLs); and `background`, the default desktop background (below) |
| `tokens` | A design-token document in the W3C Design Tokens Community Group format, 2025.10 — the format design tools export |

Pages read these tokens, and keep their own value for one that is absent:
`color.brand.50`…`800` (the primary scale), `color.ink.0`…`5` (text),
`color.paper.0`…`3` (surfaces), `color.status.{info,success,warning,danger}`
and their `-bg`, `font.family.{sans,display,mono}`, `radius.1`…`3`.

The director renders the brand before it commits and refuses one the pages
could not show: an unsupported `$type`, a value that would end its CSS
declaration, anything that would fetch (`url(`).

## Publishing

The operator renders the Branding — the platform's own tokens underneath, the
brand's over them path by path — into the `branding` ConfigMap beside Keycloak:

| File | What it is |
|---|---|
| `brand.css` | Every token as a `--brand-<group>-<token>` custom property; aliases become `var()` references |
| `brand.json` | The identity, with icons as files beside it, and the background's `sha256` and `type` |
| `brand.webmanifest` | A Web App Manifest: name, icons, `theme_color` from `color.brand.500` |
| `icon-<n>.<ext>` | An icon a data URL carried, decoded |

The `concierge` Deployment serves them at `https://id.<kernel>/branding/`
(`brand.json` with CORS), and every page loads them from there. A brand whose
tokens cannot be rendered leaves the published files as they were, and its
status says why (`Rendered=False`).

The brand's name is also the sender of every realm's mail and the label of the
clients and sign-in options a person sees in the account console.

## The default desktop background

A desktop shows the person's own background, else the workspace's, else the
cluster's default, else the built-in image. The default is a JPEG, PNG or WebP
of up to 10 MiB, too large for the `Branding` object, so the image is in the
kernel's object store and the brand names it: `identity.background` is its
`sha256`, `type` and `size`.

| Call | Who | What |
|---|---|---|
| `PUT /v1/clusters/{c}/branding/background` | `can_configure` | The image as the body. The director relays it to the operator, which reads its type from its bytes, stores it in bucket `kernel-branding` under `background/<sha256>`, and answers what it stored; the director then commits the brand naming it |
| `DELETE /v1/clusters/{c}/branding/background` | `can_configure` | Commits the brand without it |
| `GET /v1/clusters/{c}/branding/background` | `can_audit` | The image, for a console's preview |

`PUT /v1/clusters/{c}/branding` keeps the background the cluster has, whatever
its body says. The director holds no key to the store. The operator deletes a
stored image once no brand has named it for an hour.

A component reads the image with a key of its own by declaring
`requires.services.storage.branding: {}`. Per workspace and component, the
operator seeds a key in the vault and has the store allow it `Read` on
`kernel-branding/background/*` alone: it fetches an image whose hash it was
told, and cannot list, write or read anything else. The key is delivered in
the Secret `branding-reader-<component>` in the workspace's namespace
(`BRANDING_S3_ENDPOINT`, `_BUCKET`, `_REGION`, `_ACCESS_KEY`, `_SECRET_KEY`),
whose name the chart receives through `valueMapping.branding`
(`secretNameKey`, `availableKey`), with a path to the store's port. A component
that stops declaring it, and a deleted workspace, lose the key. The desktop
declares it and serves the image at `/api/v1/cluster-background?v=<sha256>`.
