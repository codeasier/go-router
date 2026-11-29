# Native xAI OAuth in the single-node launcher

The distributed binary still supports native xAI **API keys** through
`-xai-chat-models` and `GO_ROUTER_XAI_CHAT_KEY`. It has **no OAuth login or
OAuth startup flag**. Supplying a key, setting unrelated environment variables,
or naming a generic upstream does not activate the native OAuth lane.

An operator-side integration in this command package can pass a non-nil
`operatorXAIOAuth` to `prepareProviderChat`. It must supply **either** explicit
nonsecret account and connection IDs **or** a non-nil snapshot of up to 128
already-authorized xAI OAuth bindings, not both. A snapshot must have unique
connection IDs and explicit positive priorities; among active entries, the
lowest number wins. Mixed providers, invalid IDs, tied active priorities, or
no active entry fail startup. Selection happens once at startup. If the
chosen credential later becomes unavailable, the handler fails without
trying another account. No request can influence selection.

Both forms also require models from the pinned native xAI Chat catalog, an
already-open encrypted credential store, and an authorized, xAI-bound refresh
implementation and freshness margin. Startup performs no login, store
initialization, credential lookup or refresh. A listed model means the route
is configured, not that its account can currently dispatch.
At request time the existing one-attempt journal, credential manager and fixed
xAI Chat transport handle the bound account/connection. The API-key and OAuth
lanes cannot claim the same xAI namespace, and the operator integration cannot
use the generic strict proxy, supply a custom OAuth upstream, or expose a
non-loopback listener.

This is a composition boundary, not a provisioner. Before wiring it into a
released binary, verify a supported grant and refresh contract for the intended
client, trusted account binding and expiry provenance, and the operator's
record provisioning, key custody and reconciliation procedures. Do not import
another client's credentials, infer an issuer from request data, or substitute
an API key for an OAuth token. No remote supplier acceptance is implied here.
