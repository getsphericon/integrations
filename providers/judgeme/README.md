# Judge.me

`providers/judgeme` is a Data source that uses a store's shop domain and private API token. The
account is the shop domain, in lower case. A 400, 402, 404 or 422 from Judge.me is read as a shop that
needs setup.

The `reviews` topic keeps one `review/created` webhook to the address; a repeated call replaces one
that has failed, or whose `signingKey` it is not handed or differs from the token. Judge.me sends no
webhook for [imported or synced reviews](https://judge.me/help/en/articles/15000656), so those synced
from the Shop app, Etsy or Google never arrive live. A change or a later publication of a review
is not reported again. Judge.me signs with the private token, so a successful call returns it as
`signingKey` in `verification_settings`, and `VerifyCallback` checks `JUDGEME-HMAC-SHA256` with that
setting. A replaced token verifies once the subscription is set again. It signs no time, so
deduplicate by delivery ID. A new review is returned as a notification reference and read by
`ResolveNotification`.

A review is a `Review Submitted` event about its reviewer's email address, published or not, with the
rating, the product's ID and name, and whether the buyer is verified. A review of the store itself
names no product. Its title, text, pictures and the reviewer's name are not read, and a review that
was imported into Judge.me or made by the store in its admin is left out. A review written on the web
can name an email address its author did not confirm; `verifiedBuyer` is then false.

No consent and no opt-out is reported: Judge.me copies marketing consent from the store platform, and
its unsubscribe stops its own review requests.

Judge.me records a click on the link of its [confirmation email](https://judge.me/help/en/articles/14167848-review-confirmation-emails),
and the adapter does not report it: it reports events, and only a `Customer` carries `email_proven`. Judge.me also gives
no consent to go with it.

The `reviews` Import stream reads past reviews as events with the same message IDs as the live ones.
A review without a submission time or an email address is reported as `skipped` and invalid. The list
takes no date filter and is read by page number: a review added meanwhile is not passed over, one
deleted meanwhile can move another past the pages already read.

Logo: [source](https://avatars.githubusercontent.com/u/3839033?s=128&v=4)
