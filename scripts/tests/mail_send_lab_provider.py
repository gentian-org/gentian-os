#!/usr/bin/env python3
# =============================================================================
# scripts/tests/mail_send_lab_provider.py — the mail provider of
# test-mail-send-lab.sh
# =============================================================================
"""A provider's submission server, as a cluster's last hop is: STARTTLS first,
then a login, then mail. It refuses a recipient whose local part starts with
"bounce-" permanently and one starting with "defer-" for now, and prints a
line for every message it takes, with the login it was sent under."""
import asyncio, ssl, sys
from aiosmtpd.controller import Controller
from aiosmtpd.smtp import AuthResult

LOGIN, PASSWORD, CERT, KEY = sys.argv[1:5]


def authenticator(server, session, envelope, mechanism, auth_data):
    login = auth_data.login.decode()
    ok = login == LOGIN and auth_data.password.decode() == PASSWORD
    print(f"auth: {mechanism} {login} {'ok' if ok else 'refused'}", flush=True)
    if ok:
        session.lab_login = login
    return AuthResult(success=ok, handled=False)


class Handler:
    async def handle_RCPT(self, server, session, envelope, address, rcpt_options):
        local = address.split("@")[0]
        if local.startswith("bounce-"):
            return "550 5.1.1 No such user here"
        if local.startswith("defer-"):
            return "451 4.3.0 Try again later"
        envelope.rcpt_tos.append(address)
        return "250 OK"

    async def handle_DATA(self, server, session, envelope):
        # aiosmtpd gives the null sender of a bounce as "<>".
        sender = envelope.mail_from.strip("<>")
        print(f"delivered: login={getattr(session, 'lab_login', '-')} "
              f"from=<{sender}> to={','.join(envelope.rcpt_tos)}", flush=True)
        return "250 OK"


ctx = ssl.create_default_context(ssl.Purpose.CLIENT_AUTH)
ctx.load_cert_chain(CERT, KEY)
Controller(Handler(), hostname="0.0.0.0", port=587, server_hostname="provider.lab.test",
           tls_context=ctx, require_starttls=True, auth_required=True, auth_require_tls=True,
           authenticator=authenticator, ready_timeout=30).start()
print("provider: listening on 587", flush=True)
asyncio.get_event_loop().run_forever()
