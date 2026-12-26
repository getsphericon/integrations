# Meta Ads

`providers/metaads` keeps custom audiences of a Meta ad account in step with lists of people, through the
[Marketing API](https://developers.facebook.com/documentation/ads-commerce/marketing-api/audiences/guides/custom-audiences)
v27.0. A Connection is one ad account: its ID (`adAccountId`, with or without `act_`) and a system user token
(`accessToken`) of the customer's own Meta app. The account is named by the digits of its ID. There is no
OAuth.

The adapter takes `catalog.Options.HTTPClient`, sends the token to `graph.facebook.com` only, in the
`Authorization` header, follows no redirect and reads at most 4 MiB of an answer. It reads the status and the
codes of a refusal, and nothing of its text.

## The token

No review of an app is needed to work on an ad account of one's own business
([authorization](https://developers.facebook.com/documentation/ads-commerce/marketing-api/get-started/authorization)).

1. Create a Business app in the business portfolio that owns the ad account.
2. In Business Settings add an admin
   [system user](https://developers.facebook.com/docs/marketing-api/system-users/overview), assign it the ad
   account with full control, and the app.
3. Generate a token of that user for the app with `ads_management`. Choose one that never expires: the adapter
   refreshes nothing. Leave Require app secret off in the app's advanced settings, since the adapter has no app
   secret to sign its requests with.
4. A person of the business, not the system user, accepts the
   [Custom Audience terms](https://developers.facebook.com/documentation/ads-commerce/marketing-api/audiences/reference/custom-audience-terms-of-service)
   once, at `https://business.facebook.com/ads/manage/customaudiences/tos/?act=<digits of the ad account ID>`.

`CheckConnection` reads the ad account. An account that is neither active nor in its grace period (`account_status` 1 or 9), or whose terms are not accepted, is
`SETUP_REQUIRED`. It does not prove the right to change audiences: a token with `ads_read` alone may pass it.

Such an app is on the limited tier of the Marketing API, which Meta labels for development. It allows 5,000
calls of custom audiences an hour for one ad account
([rate limits](https://developers.facebook.com/documentation/ads-commerce/marketing-api/overview/rate-limiting)).

## Audiences

The external ID is the ID of the
[custom audience](https://developers.facebook.com/documentation/ads-commerce/marketing-api/reference/custom-audience).
A new one is a `CUSTOM` audience of the source `USER_PROVIDED_ONLY`. With an empty external ID the adapter
first takes the `CUSTOM` audience of the account that has exactly this name. It reads 100 pages of audiences at
most, and answers with an error beyond them.

- **The people are hashes** of SHA-256, in the columns `EMAIL` and `PHONE`. An address is hashed trimmed, in
  lowercase and with its domain in ASCII, and a number as its digits with the country code.
- **A replacement is one `usersreplace` session**, 10,000 people a request. It does not reset the learning phase
  of the ad sets ([guide](https://developers.facebook.com/documentation/ads-commerce/marketing-api/audiences/guides/custom-audiences)).
  A list of more than 1,000,000 people is `UNSUPPORTED`, and nothing changes: a longer session may not end within
  the 15 minutes of a call.
- **A request is given a minute.** A batch whose answer was lost, or that found Meta unavailable, is sent again
  up to twice, since the caller could only start a new session, after Meta has ended this one.
- **A session cut half-way leaves part of the list.** Meta ends a session 90 minutes after its first request,
  and the audience then holds only what had arrived
  ([guide](https://developers.facebook.com/documentation/ads-commerce/marketing-api/audiences/guides/custom-audiences)).
  The call answers with the failure, and the caller has to send the list again. Until Meta has ended the
  session a replacement is `TEMPORARILY_UNAVAILABLE`. People missing from a partial list are missing from an
  exclusion too.
- **An audience that was made and could not be filled is deleted.** If that fails, the next replacement finds it
  by its name.
- **An empty list deletes the audience**, and the answer is `TOO_SMALL`. Ads that use it stop, and cannot be
  restarted on it. Meta names no smallest size: an audience too small to show ads to reads as `TOO_SMALL`.
- **An audience that a look-alike is built on cannot be deleted**, which is `SETUP_REQUIRED`. Ads that use an
  audience do not keep it: they stop when it is deleted.
- Meta answers for a missing audience as for one the token may not see. The adapter calls it `MISSING` only when
  it can list the audiences of the account and it is not among them.

The state comes from `operation_status`, then from `delivery_status`:

| `operation_status`                 | `delivery_status`  | State        |
| ---------------------------------- | ------------------ | ------------ |
| 414, a replacement runs            | any                | `PROCESSING` |
| 415 failed, 471 flagged, 500 error | any                | `FAILED`     |
| 200, 411 or 412                    | 200                | `READY`      |
| 200, 411 or 412                    | 300                | `TOO_SMALL`  |
| 200, 411 or 412                    | 400 and above      | `FAILED`     |
| any other code, or another pair    |                    | `PROCESSING` |

411 (few people recognized) and 412 (many rows that are no identifier) are warnings: whether ads can be shown
is what the delivery status says. A refusal of code 100 with no other meaning is `SETUP_REQUIRED`: Meta answers
so when Require app secret is on.

## Not checked against a live account

No request was made to Meta. Meta's documentation does not say, or was not read, about these:

- That the Graph API takes a system user token in the `Authorization` header for these calls, as it is used for
  [Meta Lead Ads](../metaleads/README.md).
- That the limited tier and Standard access let a system user keep audiences. The documentation of system users
  also speaks of app review, and it lists error 270 for calls a development level does not allow.
- That `tos_accepted` of the ad account shows to a system user the terms a person accepted.
- What the answer to the making of an audience looks like; an `id` is expected.
- That a new audience takes `usersreplace` at once, and that the answer to it names the `audience_id`.
- Whether ads keep being served while a replacement runs.
- That Meta takes a batch of the same `batch_seq` again, and what it answers for the last batch of a session it
  has already ended. A refusal there is answered as a failure although the list was taken.
- Whether Meta takes a replacement of an audience after 415, a failed one.
- That the list of audiences reports those the adapter made with the subtype `CUSTOM`.
- Whether a replacement may hold no rows. The adapter deletes the audience instead.
- The smallest audience ads are shown to, and whether `delivery_status` says 300 while a list is still
  processed. A caller that reads it then takes the audience for too small until the next replacement.
- What is answered for a missing audience. 100 with subcode 33, and 803, are read as "missing or not allowed".
- The page size of the list of audiences, which is asked by 100.
- Whether 2656, 1713230, 1870090 and 1870034 come as a code or a subcode. Either is read.
- The longest name of an audience. A caller's name has at most 200 characters.
- That custom audiences work in a sandbox ad account.

## Left out

- Look-alike audiences.
- Keys beside the email address and the phone number.
- `appsecret_proof`, refreshing a token that expires, and the US Limited Data Use options.
- An account shared by another business, whose terms that business accepts.

Logo: [source](https://avatars.githubusercontent.com/u/69631?v=4&s=192)
