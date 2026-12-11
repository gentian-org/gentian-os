#!/usr/bin/env python3
# =============================================================================
# scripts/tests/mail_send_lab_build.py — the files of test-mail-send-lab.sh
# =============================================================================
"""Turn the rendered manifests of a cluster that hosts no mailboxes into the
files the Postfix container and its login check mount. Nothing is written by
hand that a chart renders: Postfix's environment and start scripts, the queue
metrics and bounce counter, the login check's dovecot.conf and the image and
command of each container are the charts' own output. What is supplied here
is what the operator supplies on a cluster: the maps and the passwd-files."""
import os, sys, yaml, pathlib, subprocess
render = pathlib.Path(sys.argv[1]); out = pathlib.Path(sys.argv[2]); out.mkdir(exist_ok=True)
def docs(f): return [d for d in yaml.safe_load_all(open(f)) if d]
def cm(dd, name): return next(d for d in dd if d['kind']=='ConfigMap' and d['metadata']['name']==name)['data']

up = docs(render/'upstream.yaml'); pf = docs(render/'postfix.yaml')
sts = next(x for x in up if x['kind']=='StatefulSet')['spec']['template']['spec']
def container(name): return next(c for c in sts['containers'] if c['name']==name)

# Postfix: the upstream chart's ConfigMap is its envFrom, with the provider's
# address and login from the Release's sensitive values.
env = dict(cm(up, 'postfix-dev')); tls = env.pop('_enable_tls.sh')
# The two keys the StatefulSet takes from the operator's ConfigMap.
env['POSTFIX_mynetworks'] = '127.0.0.0/8'
env['ALLOWED_SENDER_DOMAINS'] = 'lab.test tenant.lab.test'
(out/'postfix.env').write_text(''.join(f'{k}={v}\n' for k, v in env.items()))
(out/'postfix.image').write_text(sts['containers'][0]['image'])
d = out/'postfix'; (d/'init').mkdir(parents=True, exist_ok=True)
# The image sources an executable script in /docker-init.d into its own
# start script and runs any other with bash. The upstream chart's
# _enable_tls.sh is executable, and calls the start script's functions; this
# chart's are mounted as a ConfigMap's keys are, not executable.
def init(name, text, mode=0o644):
    (d/'init'/name).write_text(text); os.chmod(d/'init'/name, mode)
init('_enable_tls.sh', tls, 0o755)
init('gentian-edge-listeners.sh', cm(pf, 'postfix-dev-edge-listeners')['edge-listeners.sh'])
reload = cm(pf, 'postfix-dev-maps-reload')
init('gentian-maps-reload.sh', reload['maps-reload-program.sh'])
(d/'maps-reload.sh').write_text(reload['maps-reload.sh'])
# The queue metrics and the bounce counter: the observe ConfigMap, mounted
# whole at /etc/gentian-observe, and its setup script.
observe = cm(pf, 'postfix-dev-observe')
(d/'observe').mkdir(exist_ok=True)
for k, v in observe.items(): (d/'observe'/k).write_text(v)
init('gentian-observe.sh', observe['observe-setup.sh'])
(d/'gentian').mkdir(exist_ok=True)
for k, v in cm(pf, 'postfix-dev-internal-headers').items(): (d/'gentian'/k).write_text(v)
# The maps as the operator writes them for one tenant whose mail is sent
# only: who may send as which address, and the domains it sends from.
(d/'kernel-maps').mkdir(exist_ok=True)
doms = 'lab.test OK\ntenant.lab.test OK\n'
for k, v in {'virtual_mailbox_domains': doms, 'sender_access': doms,
             'virtual_alias': '', 'sending_limits': '',
             'sender_login': '/^noreply@lab\\.test$/ noreply@lab.test,noreply@tenant.lab.test\n'
                             '/^([^@]+)@tenant\\.lab\\.test$/ ${1}@tenant.lab.test,smtp-tenant\n'}.items():
    (d/'kernel-maps'/k).write_text(v)
(d/'tenant-keys').mkdir(exist_ok=True)

# The container Postfix asks about a login's sending limit.
pol = container('sending-limit')
(out/'policy.image').write_text(pol['image']); (out/'policy.args').write_text(' '.join(pol['args']) + '\n')
(out/'policy.env').write_text(''.join(f"{e['name']}={e['value']}\n" for e in pol['env']))

# The login check: Dovecot's authentication service, its configuration from
# the chart, and the passwd-files in the operator's shape.
lc = container('login-check')
(out/'login-check.image').write_text(lc['image'])
(out/'login-check.args').write_text(' '.join(lc['command'] + lc['args']) + '\n')
# Its capabilities as the chart states them: none stated is the runtime's
# default set, as in Kubernetes.
caps = lc.get('securityContext', {}).get('capabilities', {})
(out/'login-check.caps').write_text(' '.join(
    [f'--cap-drop {c}' for c in caps.get('drop', [])] + [f'--cap-add {c}' for c in caps.get('add', [])]) + '\n')
d = out/'login-check'; (d/'config').mkdir(parents=True, exist_ok=True); (d/'apppw').mkdir(exist_ok=True)
for k, v in cm(pf, 'postfix-dev-login-check').items(): (d/'config'/k).write_text(v)
def passwd(app, tenant, user, pw):
    h = subprocess.check_output(['docker','run','--rm','--entrypoint','doveadm',lc['image'],'pw','-s','ARGON2ID','-p',pw]).decode().strip()
    f = f'{app}-{tenant}'
    (d/'apppw'/f'{f}.users').write_text(f'{user}:{h}\n')
    # As passdbInclude (mail_apppassword.go) writes it.
    (d/'apppw'/f'{f}.inc').write_text("passdb %(f)s {\n  driver = passwd-file\n  passwd_file_path = /etc/dovecot/apppw/%(f)s.users\n  result_failure = continue\n  result_internalfail = continue\n}\n" % {'f': f})
passwd('tenant-apps', 'tenant', 'smtp-tenant', 'smtp-secret')
passwd('keycloak-smtp', 'tenant', 'noreply@tenant.lab.test', 'realm-secret')
