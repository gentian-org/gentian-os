---
audience: operator
type: tutorial
---

# Quickstart: Mac mini

From a new Mac mini to a running Gentian OS for one team. Do every step in
order. Run every command in the Terminal app on the Mac.

## What you need

- A Mac mini with Apple silicon, 16 GB of memory or more and 150 GB of free
  disk, connected to the network by cable.
- A credit card or a domain you already own: the platform needs a domain of
  its own.
- A password manager, and an authenticator app on your phone.

## 1. Keep the Mac awake

1. Open **System Settings → Energy**.
2. Turn on **Prevent automatic sleeping when the display is off**.
3. Turn on **Start up automatically after a power failure**.

## 2. Install Homebrew

```bash
/bin/bash -c "$(curl -fsSL https://raw.githubusercontent.com/Homebrew/install/HEAD/install.sh)"
```

When it finishes, it prints two or three lines under **Next steps**. Copy
them, paste them into the Terminal and press Enter.

## 3. Install MicroK8s

```bash
brew install --cask multipass
CPU=$(( $(sysctl -n hw.ncpu) - 2 ))
MEM=$(( $(sysctl -n hw.memsize) / 1073741824 - 4 ))
multipass launch 24.04 --name microk8s-vm --cpus $CPU --memory ${MEM}G --disk 120G
multipass exec microk8s-vm -- sudo snap install microk8s --classic --channel=1.35/stable
multipass exec microk8s-vm -- sudo usermod -a -G microk8s ubuntu
multipass exec microk8s-vm -- sudo microk8s status --wait-ready
multipass exec microk8s-vm -- sudo microk8s enable dns rbac hostpath-storage
```

## 4. Set up the virtual machine

1. Open a shell in the virtual machine:

   ```bash
   multipass shell microk8s-vm
   ```

2. Paste this block and press Enter:

   ```bash
   echo '--max-pods=220' | sudo tee -a /var/snap/microk8s/current/args/kubelet
   KEY="$(head -c 32 /dev/urandom | base64)"
   sudo tee /var/snap/microk8s/current/args/encryption-config.yaml >/dev/null <<EOF
   apiVersion: apiserver.config.k8s.io/v1
   kind: EncryptionConfiguration
   resources:
     - resources: ["secrets"]
       providers:
         - secretbox:
             keys:
               - name: key1
                 secret: ${KEY}
         - identity: {}
   EOF
   unset KEY
   sudo chmod 600 /var/snap/microk8s/current/args/encryption-config.yaml
   echo '--encryption-provider-config=/var/snap/microk8s/current/args/encryption-config.yaml' \
       | sudo tee -a /var/snap/microk8s/current/args/kube-apiserver
   sudo snap restart microk8s
   microk8s status --wait-ready
   ```

3. Leave the virtual machine:

   ```bash
   exit
   ```

## 5. Install the tools

```bash
brew install kubectl helm jq yq git gnupg python age qrencode
mkdir -p ~/.kube && chmod 0700 ~/.kube
multipass exec microk8s-vm -- sudo microk8s config > ~/.kube/config
chmod 600 ~/.kube/config
kubectl get nodes
```

The last command shows one node with the status `Ready`.

## 6. Get Gentian OS

```bash
cd ~
git clone https://github.com/gentian-org/gentian-os.git
cd gentian-os
make install-tools
```

## 7. Get a domain at Cloudflare

1. Create an account at [dash.cloudflare.com](https://dash.cloudflare.com).
2. Open **Domain Registration → Register Domains** and buy a domain, for
   example `example.com`. Use it for nothing else.

   To use a domain you already own instead: choose **Add a domain**, enter
   it, and set the two nameservers Cloudflare shows at the place you bought
   the domain. Wait until Cloudflare shows the domain as **Active**.

## 8. Create the tunnel

1. In the Cloudflare dashboard, open **Networks → Tunnels**.
2. Choose **Create a tunnel**, then **Cloudflared**.
3. Name it `mac-mini` and save.
4. On the next page, choose **macOS** as the operating system. The page
   shows install commands. Run none of them.
5. In the Terminal, run this. It waits for you to paste:

   ```bash
   read "COPIED?Paste the command here, then press Enter: "
   ```

6. In the browser, under **Or, run tunnel (manual)**, choose the copy button
   next to the command. The command ends with the tunnel token.
7. In the Terminal, paste the command and press Enter. It does not run.
8. Run this. It stores the token from the pasted command:

   ```bash
   kubectl create secret generic cf-tunnel -n default \
       --from-literal=token="${COPIED##* }"
   unset COPIED
   ```

9. Paste this block and press Enter:

   ```bash
   kubectl apply -f - <<'EOF'
   apiVersion: apps/v1
   kind: Deployment
   metadata:
     name: cloudflared
     namespace: default
   spec:
     replicas: 2
     selector:
       matchLabels:
         app: cloudflared
     template:
       metadata:
         labels:
           app: cloudflared
       spec:
         securityContext:
           runAsNonRoot: true
         containers:
           - name: cloudflared
             image: cloudflare/cloudflared:2026.10.7
             args: ["tunnel", "--no-autoupdate", "--metrics", "0.0.0.0:2000", "run"]
             env:
               - name: TUNNEL_TOKEN
                 valueFrom:
                   secretKeyRef:
                     name: cf-tunnel
                     key: token
             livenessProbe:
               httpGet:
                 path: /ready
                 port: 2000
               initialDelaySeconds: 10
               periodSeconds: 10
               failureThreshold: 1
   EOF
   ```

10. Wait a minute, then check:

    ```bash
    kubectl get pods -n default -l app=cloudflared
    ```

    Both pods show `Running`.
11. Back in the browser, the page shows the connection. Choose **Continue**.
    If a page asks for hostnames or routes, leave it empty and finish. The
    tunnel shows **Healthy**.

## 9. Create the Cloudflare API token

1. In the Cloudflare dashboard, open your profile (top right) → **Settings →
   Account API tokens**.
2. Choose **Create Token**, then **Start From Scratch**.
3. Enter the token name `gentian-mac-mini`.
4. Under **Permission policies**, in the first dropdown choose **Specified
   Domains**, and in the second your domain.
5. Open **DNS & Zones**. At **DNS** tick **Edit**. At **Zone** tick **Read**.
6. Below the list, choose **Add policy**.
7. In the new policy, leave the dropdown at **Entire Account**.
8. In its search field, type `cloudflared`. At **Cloudflare One Connector:
   cloudflared** tick **Edit**.
9. Leave **Token expiration** at **No expiration**.
10. Choose **Review token** and create the token.
11. Copy the token into your password manager. Cloudflare shows it once.

## 10. Create the deployments repository

1. Create an account at [github.com/signup](https://github.com/signup) if
   you have none.
2. Choose **+** (top right) → **New repository**.
3. Name it `gentian-deployments`, choose **Private**, add nothing else, and
   choose **Create repository**.
4. Choose your picture (top right) → **Settings → Developer settings →
   Personal access tokens → Fine-grained tokens → Generate new token**.
5. Name it `gentian-mac-mini`.
6. Under **Repository access**, choose **Only select repositories** and
   select `gentian-deployments`.
7. Under **Permissions → Repository permissions**, set **Contents** to
   **Read and write**.
8. Choose **Generate token** and copy the token into your password manager.
   GitHub shows it once.

## 11. Create a mail account for the platform

The platform sends its mail (invitations, password resets) through this
account. Use a new Gmail account that is used for nothing else.

1. Create a Google account at
   [accounts.google.com/signup](https://accounts.google.com/signup). Note
   its address, for example `my-gentian@gmail.com`.
2. Signed in to that account, open
   [myaccount.google.com/security](https://myaccount.google.com/security)
   and turn on **2-Step Verification**.
3. Open
   [myaccount.google.com/apppasswords](https://myaccount.google.com/apppasswords).
4. Enter the name `gentian` and choose **Create**.
5. Copy the 16 letters Google shows into your password manager, without the
   spaces. Google shows them once. This is the app password.

## 12. Write `install.env`

```bash
cd ~/gentian-os
cp install.env.template install.env
open -e install.env
```

Change these two lines, with your GitHub user name in the first, then save
and close:

```bash
GENTIAN_DEPLOYMENTS_REPO=https://github.com/<your GitHub user name>/gentian-deployments
GENTIAN_DEPLOYMENTS_CLUSTER_ID=mac-mini
```

## 13. Install

Think of a master password of at least 16 characters and store it in your
password manager. Then:

```bash
./install.sh --lite
```

Answer the questions like this:

| Question | Answer |
|---|---|
| Kernel domain | your domain, for example `example.com` |
| `mail.host` | `smtp.gmail.com` |
| `controlPlane.secretsAtRest` | `cluster` |
| `deployments-repository` | your GitHub user name, and the GitHub token as the password |
| `master-password` | your master password |
| DNS provider credential | the Cloudflare API token |
| Cloudflare Tunnel API token | the same Cloudflare API token again |

The install takes a while. It is ready for you when it prints
`Almost There: 1 step left`.

## 14. Finish the install

1. The installer printed the path of the recovery kit. Copy that file to a
   safe place that is not this Mac.
2. The installer printed an activation link. Open it, set a password, and add
   the account to your authenticator app.
3. Sign in at `https://platform.<your domain>/` as `admin@<your domain>`.
4. Open the **Credentials** tab.
5. At **SMTP Relay Credentials**, enter the Gmail address as the user name
   and the app password as the password, and save.
6. Go back to the Terminal and wait. The installer prints `Install Complete`,
   sets up the tenant for your team, and prints a second activation link, for
   `user-admin@<your domain>`.
7. Open the second link and set a password.
8. Sign in at `https://desktop.<your domain>/` as `user-admin@<your domain>`.

You now have two accounts:

| Account | Signs in at | Is in charge of |
|---|---|---|
| `admin@<your domain>` | `https://platform.<your domain>/` | the platform |
| `user-admin@<your domain>` | `https://desktop.<your domain>/` | your team and its apps |

## 15. Install an app

1. Install the command-line tool and sign in:

   ```bash
   cd ~/gentian-os
   make install-plugin
   echo 'export PATH="$HOME/.local/bin:$PATH"' >> ~/.zshrc
   export PATH="$HOME/.local/bin:$PATH"
   kubectl gentian login
   ```

2. The last command prints a code and opens the browser. Confirm the code,
   signed in as `user-admin@<your domain>`.
3. List the apps and install one:

   ```bash
   kubectl gentian apps list --tenant user --available
   kubectl gentian apps install <name from the list> --tenant user
   ```

The app appears on the desktop at `https://desktop.<your domain>/`.

## If something goes wrong

- Run `./install.sh` again. It continues where it stopped.
- After the Mac restarts, run `multipass list`. If `microk8s-vm` is not
  `Running`, run `multipass start microk8s-vm`.

## More

- [microk8s.md](microk8s.md): the cluster in detail.
- [cloudflare.md](cloudflare.md): the domain, the tunnel and the token in
  detail.
- [github-deployments.md](github-deployments.md): the deployments repository
  in detail.
- [GETTING-STARTED.md](../../GETTING-STARTED.md): every question the
  installer asks, mail, tenants and apps.
