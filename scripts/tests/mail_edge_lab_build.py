#!/usr/bin/env python3
# =============================================================================
# scripts/tests/mail_edge_lab_build.py — the files of test-mail-edge-lab.sh
# =============================================================================
"""Turn the rendered manifests into the files the three containers mount.
Nothing is written by hand that a chart renders: the HAProxy configuration,
dovecot.conf, Postfix's environment, its edge-listeners script and its
maps-reload scripts are the charts' own output. What is supplied here is what the operator and
cert-manager supply on a cluster: the maps, the passwd-files, a certificate."""
import os, sys, yaml, pathlib, subprocess
render = pathlib.Path(sys.argv[1]); out = pathlib.Path(sys.argv[2]); out.mkdir(exist_ok=True)
def docs(f): return [d for d in yaml.safe_load_all(open(f)) if d]
def cm(dd, name): return next(d for d in dd if d['kind']=='ConfigMap' and d['metadata']['name']==name)['data']
pods_cidr = os.environ['PODS_CIDR']

up = docs(render/'upstream.yaml'); pf = docs(render/'postfix.yaml'); dv = docs(render/'dovecot.yaml'); ed = docs(render/'edge.yaml')
# Postfix: the upstream chart's ConfigMap is its envFrom.
env = dict(cm(up, 'postfix-dev')); tls = env.pop('_enable_tls.sh')
# The two keys the StatefulSet takes from the operator's ConfigMap.
env['POSTFIX_mynetworks'] = '127.0.0.0/8,' + pods_cidr
env['ALLOWED_SENDER_DOMAINS'] = 'lab.test tenant.lab.test'
(out/'postfix.env').write_text(''.join(f'{k}={v}\n' for k, v in env.items()))
d = out/'postfix'; (d/'init').mkdir(parents=True, exist_ok=True)
(d/'init/_enable_tls.sh').write_text(tls); os.chmod(d/'init/_enable_tls.sh', 0o755)
(d/'init/gentian-edge-listeners.sh').write_text(cm(pf, 'postfix-dev-edge-listeners')['edge-listeners.sh'])
os.chmod(d/'init/gentian-edge-listeners.sh', 0o644)
# The reload when the maps change: the program it adds to supervisord, and the
# watcher that program runs.
reload = cm(pf, 'postfix-dev-maps-reload')
(d/'init/gentian-maps-reload.sh').write_text(reload['maps-reload-program.sh'])
os.chmod(d/'init/gentian-maps-reload.sh', 0o644)
(d/'maps-reload.sh').write_text(reload['maps-reload.sh'])
# The queue metrics and the bounce counter, which transport_maps names.
observe = cm(pf, 'postfix-dev-observe')
(d/'observe').mkdir(exist_ok=True)
for k, v in observe.items(): (d/'observe'/k).write_text(v)
(d/'init/gentian-observe.sh').write_text(observe['observe-setup.sh'])
os.chmod(d/'init/gentian-observe.sh', 0o644)
(d/'gentian').mkdir(exist_ok=True)
for k, v in cm(pf, 'postfix-dev-internal-headers').items(): (d/'gentian'/k).write_text(v)
# The maps, as syncPostfixVirtualMailboxMaps writes them for one tenant, laid
# out as kubelet mounts a ConfigMap: the files in a directory of their own, a
# ..data link to it, and a link per key through ..data -- so a change is a new
# directory and a moved link, as on a cluster (test-mail-edge-lab.sh, b4).
(d/'kernel-maps'/'..v1').mkdir(parents=True, exist_ok=True)
(d/'kernel-maps'/'..data').symlink_to('..v1')
doms = 'lab.test OK\ntenant.lab.test OK\n'
# A removed person's address, refused in the file Postfix asks about a
# recipient first (removedRecipients); who may send is the domains alone.
removed = 'gone@tenant.lab.test 550 5.1.1 User unknown\n'
for k, v in {'virtual_mailbox_domains': doms + removed, 'sender_access': doms,
             'virtual_mailbox_maps': '@lab.test lab.test/\n@tenant.lab.test tenant.lab.test/\n',
             # The cluster's domain for the tenant's people (mainAddress.mailTenant),
             # with the kernel realm's own address mapped to itself first.
             'virtual_alias': 'admin@lab.test admin@lab.test\n@lab.test @tenant.lab.test\n',
             # Who may send as which address (mail_sender_owners.go): the
             # realms own the kernel domain's noreply@, a person their own
             # address, the tenant's apps the tenant's domain.
             # A login with a sending limit of its own, as the operator
             # writes it from the claim (mail.sendingLimit.logins).
             'sending_limits': 'news@tenant.lab.test 3 5\n',
             'sender_login': '/^noreply@lab\\.test$/ noreply@lab.test,noreply@tenant.lab.test\n'
                             '/^([^@]+)@lab\\.test$/ ${1}@lab.test,${1}@tenant.lab.test\n'
                             '/^([^@]+)@tenant\\.lab\\.test$/ ${1}@tenant.lab.test,smtp-tenant\n'}.items():
    (d/'kernel-maps'/'..v1'/k).write_text(v)
    (d/'kernel-maps'/k).symlink_to('..data/' + k)
(d/'tenant-keys').mkdir(exist_ok=True); (d/'dkim-keys').mkdir(exist_ok=True)

# Dovecot: the chart's conf, and the passwd-files in the operator's shape.
d = out/'dovecot'; (d/'gentian').mkdir(parents=True, exist_ok=True)
for k, v in cm(dv, 'dovecot-dev-config').items(): (d/'gentian'/k).write_text(v)
(d/'apppw').mkdir(exist_ok=True); (d/'realms').mkdir(exist_ok=True); (d/'mail').mkdir(exist_ok=True)
dovecot_image = next(x for x in dv if x['kind']=='Deployment')['spec']['template']['spec']['containers'][0]['image']
def passwd(app, tenant, user, pw):
    h = subprocess.check_output(['docker','run','--rm','--entrypoint','doveadm',dovecot_image,'pw','-s','ARGON2ID','-p',pw]).decode().strip()
    f = f'{app}-{tenant}'
    (d/'apppw'/f'{f}.users').write_text(f'{user}:{h}\n')
    # As passdbInclude (mail_apppassword.go) writes it.
    (d/'apppw'/f'{f}.inc').write_text("passdb %(f)s {\n  driver = passwd-file\n  passwd_file_path = /etc/dovecot/apppw/%(f)s.users\n  result_failure = continue\n  result_internalfail = continue\n}\n" % {'f': f})
passwd('nextcloud-mail', 'tenant', 'ada@tenant.lab.test', 'imap-secret')
passwd('tenant-apps', 'tenant', 'smtp-tenant', 'smtp-secret')
passwd('keycloak-smtp', 'tenant', 'noreply@tenant.lab.test', 'realm-secret')
# A login with a sending limit of its own (sendingLimit.logins).
passwd('newsletter', 'tenant', 'news@tenant.lab.test', 'news-secret')
# The edge: the chart's haproxy.cfg.
d = out/'edge'; d.mkdir(exist_ok=True)
(d/'haproxy.cfg').write_text(cm(ed, 'mail-edge-dev-config')['haproxy.cfg'])
dep = next(x for x in ed if x['kind']=='Deployment')['spec']['template']['spec']['containers'][0]
(out/'edge.image').write_text(dep['image']); (out/'edge.args').write_text(' '.join(dep['command']+dep['args']) + '\n')
sts = next(x for x in up if x['kind']=='StatefulSet')['spec']['template']['spec']['containers'][0]
(out/'postfix.image').write_text(sts['image'])
# The container Postfix asks about a login's sending limit, as the upstream
# chart renders it into the same Pod, and the file of limits it reads.
pol = next(c for c in next(x for x in up if x['kind']=='StatefulSet')['spec']['template']['spec']['containers'] if c['name']=='sending-limit')
(out/'policy.image').write_text(pol['image']); (out/'policy.args').write_text(' '.join(pol['args']) + '\n')
(out/'policy.env').write_text(''.join(f"{e['name']}={e['value']}\n" for e in pol['env']))
ddep = next(x for x in dv if x['kind']=='Deployment')['spec']['template']['spec']['containers'][0]
(out/'dovecot.image').write_text(ddep['image']); (out/'dovecot.args').write_text(' '.join(ddep['command']+ddep['args']) + '\n')
