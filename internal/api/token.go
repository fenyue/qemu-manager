package api

// Token contract (design.md §9.1, §12):
//   - the 64-char hex token is created/read by config.EnsureToken and passed in
//     Options.Token; the API never reads the token file itself;
//   - every POST/PATCH/PUT/DELETE requires X-QM-Token, compared in constant
//     time (tokenMatches in middleware.go);
//   - the token is only exposed via the <meta name="qm-token"> placeholder in
//     GET /, and never logged or returned by JSON endpoints.
const tokenMetaName = "qm-token"
