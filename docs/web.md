# Browser search

The Compose demo enables the built-in browser. For other deployments, set
`VEDASILA_WEB=true` and restart the service. Open `/ui/` on the same origin as
`/mcp`. For local development the default address is
[http://127.0.0.1:8000/ui/](http://127.0.0.1:8000/ui/). Use HTTPS beyond loopback.

The static page is public when enabled. It contains no documents or credentials.
Choose API key or Bearer token and supply your existing MCP credential in the
Connection panel. None only works when the server explicitly allows unauthenticated
access. The page sends credentials directly to the same-origin MCP endpoint and
does not use local storage. Clear the session before leaving a shared computer.
This clears the page but does not revoke your credential.

For the demo, transfer the contents of `/run/api/key` from the `vedasila`
container directly to your local clipboard. For example, on macOS run
`docker compose exec -T vedasila cat /run/api/key | pbcopy`.
Paste into **Credential**, then clear your clipboard. Avoid shared clipboard
services and clipboard history when handling credentials.

Enter a configured repository name or leave it blank. Choose Operational, Research,
Archive or All collections. Search results show the repository, path and category.
Select a hit to open the matching section as plain Markdown with its exact revision.
A hit without a revision cannot be opened. If a source changed, search again.
Research and historical material may not reflect current practice.

![Browser search for assembly guide in the handbook repository](images/search.png)

This read-only client never calls editing or maintenance tools. It does not change
permissions associated with your credential. Public REST search remains independent.
The UI is off by default. No separate web server, JavaScript build or CDN is required.
