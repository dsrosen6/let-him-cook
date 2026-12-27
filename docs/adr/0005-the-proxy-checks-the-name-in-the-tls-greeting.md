# The proxy checks the name in the TLS greeting

A program asks the proxy for a host by name, and then starts TLS with whatever is at that host's address. Many hosts share their addresses with others, and there the name in the TLS greeting decides which site answers. So the proxy also reads that name, and passes nothing on unless it is the host that was asked for. Without this, a job with `proxy.golang.org` also reached `www.google.com`, and one with `registry.npmjs.org` reached any site on Cloudflare (tested on 2026-12-27).

The proxy looks up names itself, and checks each address right before it connects. It refuses addresses that aren't on the internet, the server's own, and those in a network that the server is attached to, because a server and its neighbours can have public addresses.

## Considered options

- **Check only the name that the proxy is asked for.** The usual way, and simpler, but it gives the results above.
- **Open the encryption with a certificate of our own.** Only this shows which site is asked for in the end. It would put the Claude token and everything else in the proxy's hands in plain text, and every tool would have to trust the certificate.
- **Refuse encrypted greetings (ECH).** Browsers send that part also when it holds nothing. Cloudflare answers it only when the name outside is its own `cloudflare-ech.com`, which the check refuses.

## Consequences

- Only TLS on port 443 gets through. A build that needs plain HTTP, SSH or another port can't have it.
- Inside the encryption a session can still ask the granted host's machines for another site, with the `Host` header. Cloudflare refused that, and Google answered: `proxy.golang.org` returned `www.google.com`. So a grant can be wider than one host, and only the choice of hosts limits that.
- A program that ignores the proxy variables has no network, and names can't be looked up inside the unit.
