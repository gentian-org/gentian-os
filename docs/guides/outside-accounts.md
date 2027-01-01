---
audience: customer, operator
type: guide
---

# Connecting Microsoft 365 and Google Workspace Accounts

**For:** workspace administrators, and the workspace's perimeter approver
**You will need:** an account that administers the workspace, an account that
may register an application at Microsoft Entra or in the Google Cloud
console, and in the workspace the home of each kind that is to be copied:
its files, its calendars, its contacts

Two bridges keep what a person has at a service outside the workspace in step
with the workspace: the **Microsoft 365 Bridge** and the **Google Workspace
Bridge**. Each person connects their own account; the bridge then copies that
person's files, calendars and contacts into their files, calendars and
contacts here, in rounds, while the person is away. The design is in
[bridges.md §4.6](../concepts/bridges.md).

## 1. What a bridge copies

| Kind | Microsoft 365 Bridge | Google Workspace Bridge | Lands in |
|---|---|---|---|
| Files | The person's OneDrive | The person's own files in Google Drive | The folder **OneDrive** or **Google Drive** of the person's files |
| Calendars | The person's Outlook calendars | The calendars the person may write to | The person's calendars |
| Contacts | The person's Outlook contacts | The person's Google contacts | The person's contacts |

Each kind is a way of its own. A way is switched on by an approval (§4) and
copies nothing before. Every way goes one of two directions:

| Direction | What happens |
|---|---|
| One way | The service is copied into the workspace. Nothing is changed at the service. What a person changes in the copy here stays here; a file changed on both sides is kept beside the new one. |
| Two way | As one way, and what a person creates, changes or deletes here is written back to their account at the service. A deletion moves the item to the trash there; nothing is deleted for good. |

Three things hold in either direction:

- A file larger than 2 GiB is left out. The person is told how many were.
- A Google document, spreadsheet or presentation arrives as an office file.
  Such a converted file is never written back.
- An event that has attendees is never written back, because that could send
  updates to them.

## 2. Register a client at the service

People sign in at the service as a client that belongs to your workspace. You
register it once, by hand, and the workspace keeps its ID and secret.

The redirect address is the same for both services:

```
https://liaison.<your workspace's domain>/connections/callback
```

### 2.1 Microsoft 365

1. In the Microsoft Entra admin center, register an application. Under
   **Supported account types**, choose a type that is not limited to one
   directory: the bridge signs people in at the common endpoint, which an
   application of a single directory cannot use.
2. Add the platform **Web** with the redirect address above.
3. Under **API permissions**, add these delegated Microsoft Graph
   permissions: `offline_access`, `Files.Read`, `Calendars.Read` and
   `Contacts.Read`. For a way that goes two way, also add `Files.ReadWrite`,
   `Calendars.ReadWrite` or `Contacts.ReadWrite`.
4. Under **Certificates & secrets**, create a client secret.
5. Note the **Application (client) ID** and the secret's value.

### 2.2 Google Workspace

1. In the Google Cloud console, create or choose a project and enable the
   **Google Drive API**, the **Google Calendar API** and the **People API**.
2. Configure the consent screen. The user type **Internal** offers the client
   to the accounts of your Google Workspace organization only, and needs no
   verification by Google.
3. Add the scopes `drive.readonly`, `calendar.readonly` and
   `contacts.readonly`. For a way that goes two way, also add `drive`,
   `calendar` or `contacts`.
4. Create an OAuth client of the type **Web application** with the redirect
   address above.
5. Note the client ID and the client secret.

## 3. Install the bridge and enter the client

1. Install the bridge from the App Store
   ([install-apps.md](install-apps.md)). A bridge has no tile: nobody opens
   it.
2. Open the **Admin Console** tile and the **Credentials** tab.
3. Enter the client ID and the client secret under **Microsoft Entra app
   registration** or **Google OAuth client**.

The bridge's pods are never handed the client secret, nor a person's lasting
credential. Both stay with the workspace's liaison, which hands the bridge a
short credential for one person and one round at a time.

## 4. Approve what the bridge asks for

The bridge waits until its requests are approved. They are the perimeter
approver's, and are listed in the **Admin Console** under **Apps**, on the
bridge, and for the whole workspace under **Perimeter**.

### 4.1 Egress

| Bridge | Request | Hosts |
|---|---|---|
| Microsoft 365 Bridge | `microsoft-graph` | `graph.microsoft.com` |
| Microsoft 365 Bridge | `onedrive-content` | Named by you at the approval |
| Google Workspace Bridge | `google-apis` | `www.googleapis.com`, `people.googleapis.com` |

Microsoft keeps the content of OneDrive files at hosts that differ per
organization, for example `<name>-my.sharepoint.com`. Name the hosts of the
Microsoft organizations your people sign in to when you approve
`onedrive-content`. Until it is approved, no file is copied.

### 4.2 The ways and their direction

Approve **files**, **calendars** and **contacts** each on their own; leave
out a kind that should not be copied. The approval asks for the
**Direction**:

- **One way** asks each person for the rights to read at the service.
- **Two way** asks each person for the rights to read and write. It gives the
  bridge write access to people's accounts at the service.

Approving a way again replaces its direction. From the command line:

```bash
kubectl gentian exposures requests --tenant <tenant>
kubectl gentian exposures approve microsoft-365-bridge-ce files --tenant <tenant> --direction twoWay
```

The bridges are installed as `microsoft-365-bridge-ce` and
`google-workspace-bridge-ce`.

## 5. Settings

The installed bridge has a **Settings** part in the **Admin Console** under
**Apps**. A workspace administrator changes it; saving is a commit, and the
values take effect once the cluster has synced.

| Setting | Values | Default |
|---|---|---|
| Time between rounds | Every 15 minutes, every hour, every 6 hours, once a day | Every 15 minutes |
| Hold back many deletions (percent) | 0 to 90; 0 switches the brake off | 25 |
| Files, calendars, contacts: one way or both ways | One way, both ways | As approved |

- **Time between rounds.** A change on either side is on the other after the
  next round at the latest. Shorter rounds mean more requests to the service
  for every connected person.
- **Hold back many deletions.** See §7. Switching the brake off sends the
  deletions that are held at that time.
- **One way or both ways.** Holds a way that was approved two way to one way.
  It never widens an approval: a way approved one way stays one way.

From the command line:

```bash
kubectl gentian apps settings microsoft-365-bridge-ce --tenant <tenant>
kubectl gentian apps settings microsoft-365-bridge-ce --tenant <tenant> --set interval=1h
```

## 6. What each person does

Nobody is connected by the install or by an approval.

1. On the desktop, open **Account** and the **Connections** tab.
2. Choose **Connect** on the bridge's row and sign in at the service. The
   service shows what the bridge asks for.
3. The first copy starts by itself. The row then shows, per kind, how many
   items are in step and when the last round ran, or that it failed.

**Connect again** appears on the row when the rights asked for are no longer
the ones the person gave: a way was approved, or a direction changed, after
they connected. Nothing of theirs is written back to the service until they
have connected again.

**Disconnect** ends the copying. What was copied stays in the workspace.

## 7. Many deletions at once

Where a kind goes two way, a deletion here moves the item to the trash at the
service. A round that would do so for more than 10 items and for more than
the set share of what the bridge keeps in step for that person and kind
sends none of those deletions. Everything else in the round goes through.

The person's row under **Connections** then says how many deletions of which
kind are held back, and offers two answers:

- **Move them to the trash there** sends the deletions with the next round.
- **Bring them back here** restores the items in the workspace from the
  service with the next round.

Held deletions stay held until the person answers. An answer is refused when
the number of held deletions changed since it was shown; the row then shows
the new number.

## 8. When nothing is copied

- **The bridge's row is missing under Connections.** No way of the bridge is
  approved.
- **The sign-in at the service fails.** Check that the client is entered
  under **Credentials**, and compare its redirect address and its
  permissions or scopes with §2. A Microsoft application of a
  single directory cannot be used.
- **Calendars and contacts arrive, files do not.** For the Microsoft 365
  Bridge, `onedrive-content` is not approved or names other hosts than the
  ones the files are kept at.
- **Changes here do not reach the service.** The way goes one way, by its
  approval or by the setting in §5; the person has not connected again since
  the direction changed; or the item is one that is never written back (§1).
- **A round failed.** The row under **Connections** says so per kind. The
  bridge's log names the request that failed.
