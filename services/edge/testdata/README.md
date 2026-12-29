# testdata

Rendered edge configurations, committed so a change to TLS-mode output has to be
deliberate. `ci/scripts/edge-checks.sh` renders each mode with the fixed
environment below and diffs the result against these files:

| File | Rendered from | Environment |
|---|---|---|
| `bootstrap.golden.conf` | `templates/bootstrap.conf`, no certificate | `EDGE_SERVER_NAME=play.example.com` |
| `tls.golden.conf` | `templates/tls.conf`, certificate present | as above, no `EDGE_SITE_URL` |
| `tls-site.golden.conf` | `templates/tls.conf`, certificate present | as above, `EDGE_SITE_URL=http://wiki-site:8080` |

`behind-proxy` mode has no golden: it is asserted live instead, by
`ci/scripts/edge-checks.sh`, because the client address it forwards is a
behaviour and not a text.

They were captured from the tree before the `behind-proxy` mode existed, which is
what makes them a regression test for "TLS mode renders exactly as it did".
Regenerating one is a decision that needs to be in the commit message, not a
side effect of the test failing.
