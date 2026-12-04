---
audience: operator
type: guide
---

# Setting Up a Mail Relay

**For:** cluster administrators
**You will need:** an account at a mail provider that accepts mail for
sending (SMTP submission), and `admin@<your domain>`

A cluster installed with `./install.sh --lite` sends no mail: invitations are
shown as links ([invite-people.md](invite-people.md)) and nobody can reset a
lost password. A relay turns mail on. The cluster's Postfix hands its mail on
through the relay's account, and keeps no mailboxes. Workspaces and the
platform's sign-in send to Postfix with logins of their own; only Postfix
holds the relay's. The design is in [mail.md](../concepts/mail.md).

## 1. Get an account at a relay

Any provider that accepts SMTP submission with a user name and password will
do. A Gmail account used for nothing else works like this:

1. Create a Google account at
   [accounts.google.com/signup](https://accounts.google.com/signup).
2. Signed in to it, open
   [myaccount.google.com/security](https://myaccount.google.com/security) and
   turn on **2-Step Verification**.
3. Open
   [myaccount.google.com/apppasswords](https://myaccount.google.com/apppasswords),
   enter the name `gentian` and choose **Create**.
4. Copy the 16 letters Google shows into your password manager, without the
   spaces. This is the app password.

The relay's host is then `smtp.gmail.com`, its port `587`, the user name the
Gmail address, and the password the app password.

## 2. Name the relay

1. Sign in at `https://platform.<your domain>/` as `admin@<your domain>`.
2. Open the **Cluster settings** tab.
3. Set `mail.host` to the relay's host and `mail.port` to its port, and
   choose **Save**.

Do this first: the credentials in §3 are checked against this host.

## 3. Enter the relay's login

1. Open the **Credentials** tab.
2. Under **SMTP Relay Credentials**, enter the user name and the password.
3. Save. The cluster checks the login at the relay before it keeps it.

Workspaces send mail through the relay from then on: invitations go out by
mail, and people can reset a lost password. Mail sent before the relay was
named waited in Postfix's queue and goes out now.

## 4. Mail from the platform's own sign-in

The platform administrator's sign-in, at `https://platform.<your domain>/`,
sends through the cluster's Postfix like every workspace, and so through the
relay once §2 and §3 are done. There is nothing more to do.
