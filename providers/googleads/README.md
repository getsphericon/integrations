# Google Ads

`providers/googleads` keeps a [Customer Match](https://developers.google.com/data-manager/api/devguides/audiences/google-ads/customer-match)
list of a Google Ads account in step with a list of people, through the Data Manager API, and reads what its
campaigns spent, through the Google Ads API. It needs no developer token.

## Set up

1. In a Google Cloud project of your own, enable the **Data Manager API**.
2. Create a service account there and give it the role **Service Usage Consumer**
   (`roles/serviceusage.serviceUsageConsumer`).
3. Create a JSON key of the service account. An organization made since May 2024 may forbid such keys, until
   its administrator lifts the constraint `iam.disableServiceAccountKeyCreation`.
4. In Google Ads, open Admin, Access and security, and add the email address of the service account with
   **Standard** access. Another administrator may have to approve it.

To read [spend](#spend) too, on the same project and service account:

1. Enable the **Google Ads API**.
2. On the overview page of the Google Ads API in the Cloud project, apply for **Explorer access**. A new project
   has Test access, which reads test accounts only. Explorer access allows 2,880 operations a day on real accounts
   ([access levels](https://developers.google.com/google-ads/api/docs/api-policy/access-levels)).
3. **Read only** access in Google Ads is enough for reading.

A connection made for audiences goes on as before without these steps: its check says that it may not read spend.

An account without 90 days of history and USD 50,000 of lifetime spend can use a list **only for observation
and exclusion**, not to target ads ([policy](https://support.google.com/adspolicy/answer/6299717)). The account
also needs a good history of policy compliance and payments.

**Connecting the account states that its owner accepts Google's Customer Match terms**: every list is sent
with them as accepted.

## Settings

| Setting             | Meaning                                                                                  |
| ------------------- | ---------------------------------------------------------------------------------------- |
| `customerId`        | The ID of the account, with or without dashes. Its ten digits name the account.          |
| `managerId`         | Optional. The manager account the service account was added to (`login-account`, `login-customer-id`). |
| `serviceAccountKey` | The text of the JSON key file. A secret.                                                 |
| `euConsent`         | `granted` states the consents below. `notStated`, the default, states none.              |

Of the key file only `client_email`, `private_key` and `private_key_id` are read, and `type` has to be
`service_account`. The token is always asked for at `oauth2.googleapis.com`: the `token_uri` of the file is
ignored, or whoever pastes a key would choose an address the server calls. Each operation gets a token by a
signed JWT, and the adapter keeps none.

`CheckConnection` lists one user list and asks for one figure of spend, which answers `PERMISSION_AD_SPEND_READ`.
The Data Manager API tells no name of the account.

The adapter takes `catalog.Options.HTTPClient` and sends nothing to other than `oauth2.googleapis.com`,
`datamanager.googleapis.com` and `googleads.googleapis.com`. Of a refusal it reads the status, the reasons and the
wait asked for, and nothing of its text.

## Consent

`granted` sends `adUserData` and `adPersonalization` as `CONSENT_GRANTED` with every list. It is the statement
of the account's owner that **every person of the lists** consented to the use of their data for ads and to
personalized ads. Without it no consent is sent, and
[Google does not process](https://support.google.com/google-ads/answer/14310715) people of the European Economic
Area. Google's [EU user consent policy](https://www.google.com/about/company/user-consent-policy-help) covers the
United Kingdom and Switzerland too.

## Audiences

The external ID is the ID of the user list. A list is made under the audience's name, for first-party contact
information, and keeps a member for 540 days, so a caller sends the list again before that. A list of the same
name that is not read-only is taken for one whose making was cut short. An email address is sent in lowercase
without whitespace, and for `gmail.com` and `googlemail.com` without the dots and the `+suffix` of the local
part. A phone number is sent in E.164 with the `+`. Both are sent as SHA-256 hashes only.

Google replaces a list in two steps, so a replacement ends in later readings, which need the `progress` of the
last answer:

1. `ReplaceAdAudience` adds every person, at most 10,000 a request and as many in each request as in the
   others, and answers `PROCESSING`. The people who left are still in the list.
2. A reading asks about each request, 50 at most. Once all have succeeded it removes the members
   [last added before](https://developers.google.com/data-manager/api/devguides/audiences/google-ads/customer-match/remove-all-members)
   the replacement began, less a minute. The time is Google's, read from the `Date` of its token answer, so the
   clock of the server plays no part.
3. A reading that finds the removal done reads the list and answers `READY` with no progress, or `FAILED` when
   the list is closed.

Read again within minutes while the progress of a `PROCESSING` answer changes, and hourly otherwise.

- **A request that failed removes nothing**: the state is `FAILED`, or the removal would empty the list. When
  Google names a missing or denied consent as a reason, `SETUP_REQUIRED` stands beside it.
- **A partial success counts as one.** Google left out records it could not read and would not read next time
  either. To keep the members before because of them would keep the people who left. A removal that partly
  succeeds is `FAILED`.
- **A replacement drops the one under way.** Its own removal covers both, but a list replaced more often than
  Google takes it in never has anybody removed. Google may take 24 hours.
- **An ingest that fails half-way** answers why. The members before stay, those already added beside them, until
  a later replacement. A list made in that call is deleted, except one Google does not find yet: it is kept, and
  its ID is answered beside the issue.
- **Fewer than 100 people** delete the list, and the answer is `TOO_SMALL` with no ID.
- **A list in use cannot be deleted**, so it is emptied: every member added until now is removed. The answer
  keeps the ID, is `PROCESSING` with `SETUP_REQUIRED` beside it, and a reading that finds the removal done answers
  `TOO_SMALL` with that issue. The next replacement tries the deletion again. A caller that reads the list after
  that, with nothing under way, is told what Google says of it, which may be `READY` for a list of nobody.
- With nothing under way a reading answers `FAILED` for a closed list, `TOO_SMALL` when Google reports a size
  from 1 to 99 and none above, and `READY` otherwise. A size of 0 may be one Google has not counted yet.
- A list of more than 1,000,000 people is `UNSUPPORTED`.

## Spend

`ReadAdSpend` asks [`GoogleAdsService.Search`](https://developers.google.com/google-ads/api/rest/common/search) of
version 26 of the API, which is
[sunset in November 2027](https://developers.google.com/google-ads/api/docs/sunset-dates), for the `campaign`
resource by `segments.date`.

- **Every campaign that has a figure** on a day is read: nothing is filtered by status or type, so removed and
  paused campaigns and [Performance Max](https://developers.google.com/google-ads/api/performance-max/reporting)
  are among them. The API, unlike the Google Ads UI,
  [does not leave removed campaigns out](https://developers.google.com/google-ads/api/docs/reporting/uireports). A day on which a campaign's cost, impressions and clicks are all zero
  [has no row](https://developers.google.com/google-ads/api/docs/reporting/zero-metrics), and the caller takes that
  for zero. A day of impressions that cost nothing is told as `0`.
- **The amount** is `metrics.cost_micros`, in millionths of the account's currency whatever its
  [minimum unit](https://developers.google.com/google-ads/api/data/codes-formats), written as an exact decimal.
- **A day** is that of the account's [time zone](https://developers.google.com/google-ads/api/docs/query/date-ranges).
  Google keeps figures by day for 37 months, and the manifest declares 1095 days.
- **Google corrects figures** afterwards: it
  [removes invalid traffic and adjusts costs](https://support.google.com/google-ads/answer/2544985) a day or more
  later, so the caller reads the same days again.
- **One account is read**, that of `customerId`. A manager account has no figures of its own and is not expanded
  into its accounts: a read of one answers `SETUP_REQUIRED` naming `customerId`. Connect each account that runs
  ads, so none is counted twice.
- **A page** is 1,000 rows and one query of its own, which costs one of the project's daily operations. Google
  caches the result of a query, and a page fetched by its
  [token](https://developers.google.com/google-ads/api/docs/reporting/paging) costs none, but a token expires after
  about two hours. The adapter pays for a query a page instead, so a checkpoint never expires: it is a day, at which
  the next page starts anew, or the last campaign of a day longer than a page.
- **A refusal**: a quota is `THROTTLED`, with the wait Google asks for; a server error or a lost answer is
  `TEMPORARILY_UNAVAILABLE`; a user without access to the account is `PERMISSION_DENIED`; an API not enabled, a
  project of Test access or an account that is closed is `SETUP_REQUIRED`.

## Not checked against a live account

- That an ingest takes `compositeData` with `userData` as the guide shows, and the shape of the answer of a
  request's state, with one destination.
- That "last added" is the time Google got the request, and that a member sent again counts as added again.
- That the `Date` of a token answer agrees with the clock of the Data Manager API within a minute.
- The form of a request ID. One of up to 512 letters, digits and `._~:/+=-` is taken.
- What a request that Google does not know is answered with; `NOT_FOUND` and `REQUEST_TOO_OLD` are read as
  failed.
- That a missing list is answered with `NOT_FOUND`, `INVALID_USER_LIST_ID` or 403. After a 403 the lists of the
  account are listed, and the list is gone when it is not among them.
- Where the reasons of a refusal are: `error.status`, `error.details[].reason` and the field violations are read.
- The reasons of a failed request in `errorInfo.errorCounts[].reason`; those ending in `NO_CONSENT` or
  `DENIED_CONSENT` are read.
- What a deletion of a list that a campaign uses is answered with. Any 400 is read as `SETUP_REQUIRED`, and
  the list is then emptied.
- That a list takes a removal as of the very time of the request.
- The filter by `display_name` with a quote in it, and how long a name Google takes.
- When Google reports the sizes of a list.
- Whether a key of a new account works before its access was approved, and Customer Match on a test account.
- That Explorer access is granted to a project that has nothing but a service account, and reads a real account.
- That **Read only** access of a service account is enough for the Google Ads API.
- That the API leaves a developer token out: the
  [REST guide](https://developers.google.com/google-ads/api/rest/auth) still asks for one, while the
  [developer token page](https://developers.google.com/google-ads/api/docs/api-policy/developer-token) says they
  were sunset on 9 September 2026.
- That a cost, a number of impressions or of clicks that is zero is written as `"0"`, not left out. A row without
  its cost fails its page.
- That an answer of no rows names its `fieldMask`. An answer without one fails.
- That the figures add up to those of the Google Ads UI, removed campaigns among them.
- Whether a cost can be negative. Google documents none, the contract takes none, and such a row fails its page at
  every read.
- The codes of a refusal and of a quota in a REST answer.

Logo: [source](https://avatars.githubusercontent.com/u/4551618?s=128&v=4)
