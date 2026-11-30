# Argo Server Auth Mode

You can configure how the Argo Server authenticates to Kubernetes:

* `server`: In [hosted mode](argo-server.md#hosted-mode), use the Server's Service Account. In [local mode](argo-server.md#local-mode), use your local kube config.
* `client`: Use the Kubernetes [bearer token of clients](access-token.md). The Server validates the token with a [`SelfSubjectReview`](https://kubernetes.io/docs/reference/access-authn-authz/authentication/#self-subject-review) before serving a request, so this mode requires Kubernetes 1.28 or later. Successful reviews are cached for `ARGO_SERVER_TOKEN_REVIEW_CACHE_TTL` (default `1m`) to limit API server load.
* `sso`: Use [single sign-on](argo-server-sso.md). This uses the same SA as `server` for RBAC, unless you have enabled [SSO RBAC](argo-server-sso.md#sso-rbac).
  It can also accept [bearer tokens from the OIDC provider](argo-server-sso.md#bearer-tokens-from-the-oidc-provider).
* `header`: Use [trusted HTTP headers](argo-server-header-auth.md) from a reverse proxy for authentication.

!!! Warning
    Header authentication trusts the configured HTTP headers to identify the user.
    You must deploy Argo Server behind a trusted reverse proxy that authenticates the user.
    The proxy must remove or overwrite any client-supplied identity headers before forwarding requests.

The default is `client`.

To configure the Server's auth modes, use one or multiple `--auth-mode` flags. For example:

```bash
argo server --auth-mode=sso --auth-mode=client
```
