# Mobile Setup: mic access, PWA install, and three copy-paste HTTPS paths

This guide explains **why** your phone needs HTTPS before anything else works,
and gives you three ways to get there. Pick whichever fits your setup — all
three end with the Workbench web console open on your phone, microphone
working, and an "Install" button in your browser.

---

## Why HTTPS is required (the 60-second version)

Two phone features the Workbench relies on are **blocked by browsers on
plain-HTTP pages**:

1. **Microphone / voice input.** Browsers only grant `getUserMedia` (the mic
   API) to *secure contexts*: `https://…`, `http://localhost`, or `http://*.local`
   in some cases. A plain address like `http://192.0.2.50:7777` (a LAN IP or
   raw hostname over HTTP) is silently denied the mic — no prompt, no error
   you can fix in the app.
2. **PWA install ("Add to Home Screen" with a real icon + offline shell).**
   Installing a Progressive Web App requires a [web app manifest](https://web.dev/learn/pwa/install)
   served over HTTPS. iOS Safari and Android Chrome both enforce this.

So: the server on your machine can stay plain HTTP behind the scenes, but the
URL your phone opens must be HTTPS. The three paths below all do that with
zero or near-zero config.

---

## Path 1 — Tailscale (easiest, private, recommended)

Tailscale gives every device a private HTTPS identity via its built-in
certificate authority. No ports open to the internet, no DNS records.

**On the server (where Workbench runs):**

```bash
# 1. Install tailscale (once)
curl -fsSL https://tailscale.com/install.sh | sh

# 2. Put the auth key in the deployment env (deploy/oss/.env):
echo "TAILSCALE_AUTHKEY=tskey-auth-XXXXXXXX" >> deploy/oss/.env

# 3. Start Workbench (binds loopback only — safe):
cd deploy/oss && docker compose up -d

# 4. Log this machine into your tailnet:
sudo tailscale up
# 5. Turn on HTTPS certificates for this node:
sudo tailscale cert --force renew
```

**On your phone:** install the Tailscale app, log into the same tailnet, then
open `https://<your-server-name>.<tailnet-name>.ts.net:7777`. The certificate
is trusted by the OS, the mic works, and "Add to Home Screen" installs the PWA.

> Tip: `tailscale serve https / http://127.0.0.1:7777` publishes it on port
> 443 so you can drop the `:7777`.

---

## Path 2 — Caddy automatic Let's Encrypt HTTPS (best for a real domain)

If you own a domain, Caddy obtains and renews certificates automatically.
The repo ships the compose overlay:

**On the server:**

```bash
cd deploy/oss
cp .env.example .env
# Edit .env: set the domain your DNS points at this machine.
#   WORKBENCH_DOMAIN=workbench.example.com
#   ACME_EMAIL=you@example.com

# Point a DNS A/AAAA record for that domain at this machine first,
# then start both containers (workbench + caddy):
docker compose -f docker-compose.yml -f docker-compose.caddy.yml up -d
```

Caddy listens on 80/443, proxies to the workbench container, and renews
certificates ~30 days before expiry — forever, unattended.

**On your phone:** open `https://workbench.example.com`. Done.

The `Caddyfile.example` also sets HSTS, so after the first visit your phone
will refuse to fall back to HTTP for that host.

---

## Path 3 — Cloudflare Tunnel (`cloudflared`, no open ports at all)

If you use Cloudflare DNS (free tier is fine), a tunnel gives you HTTPS on
your domain without opening a single inbound port.

```bash
# On the server:
# 1. Install cloudflared
#    (Arch/Omarchy: yay -S cloudflared ; Debian: apt install cloudflared)

# 2. Authenticate (opens a browser to log into Cloudflare):
cloudflared tunnel login

# 3. Create + run a tunnel pointing at the local workbench:
cloudflared tunnel create workbench
cloudflared tunnel route dns workbench workbench.example.com
cloudflared tunnel run --url http://127.0.0.1:7777 workbench
```

Optionally install it as a service so it survives reboots:

```bash
sudo cloudflared service install   # systemd unit
```

**On your phone:** open `https://workbench.example.com` — Cloudflare serves a
trusted certificate; mic and PWA install both work.

---

## After you have HTTPS: install the PWA

- **iPhone (Safari):** Share button → **Add to Home Screen**. The icon and
  full-screen shell install.
- **Android (Chrome):** menu ⋮ → **Install app** (or the install banner).
- **Any Chromium browser:** the install icon in the address bar.

Once installed, the Workbench opens like a native app, keeps its session, and
the voice button records through the system microphone.

---

## Troubleshooting

| Symptom | Fix |
| --- | --- |
| Mic button does nothing, no permission prompt | You are on `http://` — see above; only HTTPS (or localhost) gets the mic. |
| Certificate warning in the browser | The `tailscale cert` / Caddy / Cloudflare cert has not finished; wait ~30 s and reload. |
| Caddy logs "all SSH requests are erroring" | DNS does not point at this machine, or port 80/443 is blocked. |
| PWA install button never appears | Manifest is only served over HTTPS; confirm the padlock before installing. |

Still stuck? Open an issue on the repository with your path number and the
first 20 lines of the container/tunnel logs.