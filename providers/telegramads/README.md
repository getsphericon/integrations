# Telegram Ads

`providers/telegramads` keeps audiences of phone numbers of a Telegram Ads account in step with lists of people,
through the [Telegram Ads API](https://ads.telegram.org/docs/api). A Connection is one advertiser account: its
API token (`accessToken`). The account is named by its `account_id`. There is no OAuth.

The adapter takes `catalog.Options.HTTPClient`, sends the token to `promoteapi.telegram.org` only, in the
`Authorization` header, follows no redirect and reads at most 4 MiB of an answer. It reads the status and the
error code of a refusal, and puts no code into an error.

## The token

1. Sign in to Telegram Ads as the owner of the advertiser account.
2. Copy the token from <https://ads.telegram.org/account/api>.

Audiences are not enabled for every account. `CheckConnection` reads the account and asks for one audience, so
that such an account (`RETARGETING_DISABLED`) is `SETUP_REQUIRED` at once.

## Audiences

The external ID is the `audience_id`. With an empty external ID the adapter first takes the audience of the
account that has exactly this title, and makes one when there is none.

- **Phone numbers only.** Telegram takes no email addresses, so a person without a phone number is left out.
- **The people are hashes.** A number is sent as SHA-256, in lowercase hex, of its digits with the country code
  and no plus, such as `14155550100`.
- **A title takes 64 bytes**: the two clients name 64 characters for a new audience and 64 bytes for an edit.
  A longer name is cut between characters and ends in ` #` and 12 characters of the SHA-256 of the whole name,
  so that two names never share a title.
- **A replacement keeps the audience and its ID**, since ads point to it. The first request empties it and adds
  10,000 numbers, and each of the others adds 10,000 more. A new audience is made with the first 10,000, since
  Telegram may want numbers to make one, and is then filled in the same way. A list of more than 1,000,000 people is
  `UNSUPPORTED`, and nothing changes.
- **Meanwhile the audience holds part of the list.** It does so too after a failure half-way, until the caller
  sends the list again. People who are not yet back are missing from an exclusion too, so ads that leave the
  list out may reach them.
- **The answer to a failure names the audience** once the adapter knows it, so that the caller can delete it:
  also when the answers to a batch were lost or cut, and when the call ran out of time. A cancelled call is an
  error, as is a call over gRPC whose deadline ended, and a making that was never answered names nothing.
- **A request is given two minutes.** A batch whose answer was lost is sent again up to twice, since it sets the
  same numbers. A `FLOOD_WAIT` of up to 60 seconds is waited out, ten times at most for one request and only if
  the wait ends within the call. A longer one is `THROTTLED`.
- **A first request that Telegram carries out late**, after its repeat and the later batches, empties the
  audience again and leaves it the first batch only. The call is answered as a success, and the next
  replacement repairs it. The two minutes are there to make this unlikely.
- **An empty list empties the audience** and keeps it, and the answer is `TOO_SMALL` with its ID. With no
  audience of the name, the answer is `TOO_SMALL` without an ID.
- **An audience that ads use cannot be deleted.** The adapter empties it first, so that the people leave at
  once, and answers `SETUP_REQUIRED`. When Telegram refuses a deletion with a code that may be about the
  audience, it is read again: with no ad on it the refusal stands and nothing is emptied, and with ads, or
  without their number, it is emptied.
- **A missing audience** is `MISSING` only when Telegram answers a question about it, or the list of
  audiences, without it.

The state comes from the size of the audience, which is approximate:

| Size | From a replacement | From a reading |
| ---- | ------------------ | -------------- |
| 0    | `PROCESSING`       | `TOO_SMALL`    |
| more | `READY`            | `READY`        |

A code that says a request is invalid (`*_INVALID`, `*_REQUIRED`, `*_TOO_LONG` and the like) is
`UNSUPPORTED`, and one that is not known is `TEMPORARILY_UNAVAILABLE`. Either of them, with a status under 500,
may be about the audience.

## Limits

10,000 numbers a request, 1,000,000 in an audience, and 64 bytes a title. One person is enough for an audience. Telegram publishes no rate
limit.

## Not checked against a live account

No request was made to Telegram, and **Telegram's own reference was not read**: it opens only to a signed-in
advertiser. The methods, fields, codes and limits are from two public clients that say they were made from it,
[TeleAd](https://github.com/Elimeshi1/TeleAd) and
[telegram-ads-mcp](https://github.com/furkankoykiran/telegram-ads-mcp). These are not known for certain:

- How a number is written before it is hashed. Neither client says. The form used here is the one a Russian
  agency, medianation.ru, gives for a number uploaded to Telegram Ads. If it is wrong, Telegram matches nobody,
  and nothing says so: the size may well count the hashes all the same.
- The fields of the answers: `account_id` of the account, `total_count` and `audiences` of the list, and
  `audience_id`, `title`, `size` and `ads_count` of an audience.
- What is answered for a missing audience, and for the deletion of one that ads use.
- Whether `size` and `ads_count` are up to date in the answer to an edit, and how soon.
- Whether ads keep being served while an audience is filled again, or after it was emptied, and to whom.
- That Telegram keeps a title as it was given. If it changes one, a lost answer to the making of an audience
  leads to a second audience.
- The rate limits, and whether `FLOOD_WAIT_<n>` is how they are told.
- Whether `editAudience` takes a reset without numbers, which is read from the documented range of 0 to
  10,000. One client says that a new audience needs numbers, so none is made without.

## Left out

- The related accounts of a main account.
- Ads and pixel events.

Logo: [source](https://telegram.org/img/apple-touch-icon.png)
