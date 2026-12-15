# Changelog

## 2.6.0

- Add `context.Context` support for cancellation and deadlines. Every method that calls Oso Cloud now has a `Ctx` variant that takes a `ctx context.Context` as its first argument and is otherwise identical, e.g. `AuthorizeCtx(ctx, actor, action, resource)`, `ListCtx`, `InsertCtx`, `BatchCtx`, `AuthorizeLocalCtx`, `QueryBuilder.EvaluateCtx`, and `ParityHandle.ExpectCtx`. Cancelling `ctx` or passing its deadline stops the whole call: the in-flight request, retries and their backoff, the fallback request, and the `Retry-After` wait before re-requesting a list page that isn't ready yet. The returned error matches `context.Canceled` or `context.DeadlineExceeded` with `errors.Is`.
- The `...WithContext` methods still take context facts, not a `context.Context`. Their variants are named `...WithContextCtx` (e.g. `AuthorizeWithContextCtx(ctx, actor, action, resource, contextFacts)`).
- Existing methods are unchanged and keep running with `context.Background()`.
- The `Ctx` methods are part of the `OsoClient` interface. If you implement `OsoClient` yourself (e.g. a test fake), add them, or embed `OsoClient` in your type.

## 2.5.0

- Add `ClientOptions.HttpClient` and `NewClientWithOptions()`, letting you supply a custom `*http.Client` (e.g. for custom timeouts, proxies, TLS configuration, or a custom `http.RoundTripper` for tracing). Oso's own retry/backoff behavior continues to run on top of the supplied client. If a fallback URL is also configured, the custom client is reused for fallback requests.
