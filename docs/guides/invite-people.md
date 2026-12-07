---
audience: customer, operator
type: guide
---

# Inviting People to a Workspace

**For:** workspace administrators
**You will need:** an account that administers the workspace, for example
the administrator after the [Mac mini quickstart](quickstart-mac-mini.md),
signed in at `https://<your domain>/` with **Sign in as the administrator**

Everybody in a workspace has an account that was made by an invitation. The
person sets their own password from a link; nobody else ever knows it. The
design is in [iam.md](../concepts/iam.md).

## 1. Invite someone

1. Sign in at `https://desktop.<your domain>/` and open the **Admin Console**
   tile.
2. Open the **Members** tab.
3. Under **Invite a member**, enter the first name, the last name, the
   username and the invitation email.
4. Tick the positions they hold beyond **User**. **User** lets them sign in to
   the desktop and brings no app; **All apps** gives them every app.
5. Choose **Send invitation**.

## 2. Hand over the link when there is no mail

A workspace without a mail relay sends no mail. The invitation is then shown
as a link, with a button to copy it. Give the link to the person yourself,
over a channel you trust. It is good once, and it expires at the time shown
beside it.

To see it again, find the person in the **Members** tab, still marked
**invited**, and choose **Show invitation link**. Once the person has set a
password there is no link any more: a lost password is reset by mail, so it
needs a relay ([mail-relay.md](mail-relay.md)).
