# Google Ads

`providers/googleads` keeps a [Customer Match](https://developers.google.com/data-manager/api/devguides/audiences/google-ads/customer-match)
list of a Google Ads account in step with a list of people, through the Data Manager API. It needs no
developer token and no approval of an application.

## Set up

1. In a Google Cloud project of your own, enable the **Data Manager API**.
2. Create a service account there and give it the role **Service Usage Consumer**
   (`roles/serviceusage.serviceUsageConsumer`).
3. Create a JSON key of the service account. An organization made since May 2024 may forbid such keys, until
   its administrator lifts the constraint `iam.disableServiceAccountKeyCreation`.
4. In Google Ads, open Admin, Access and security, and add the email address of the service account with
   **Standard** access. Another administrator may have to approve it.

An account without 90 days of history and USD 50,000 of lifetime spend can use a list **only for observation
and exclusion**, not to target ads ([policy](https://support.google.com/adspolicy/answer/6299717)). The account
also needs a good history of policy compliance and payments.

**Connecting the account states that its owner accepts Google's Customer Match terms**: every list is sent
with them as accepted.

## Settings

| Setting             | Meaning                                                                                  |
| ------------------- | ---------------------------------------------------------------------------------------- |
| `customerId`        | The ID of the account, with or without dashes. Its ten digits name the account.          |
| `managerId`         | Optional. The manager account the service account was added to (`login-account`).        |
| `serviceAccountKey` | The text of the JSON key file. A secret.                                                 |
| `euConsent`         | `granted` states the consents below. `notStated`, the default, states none.              |

Of the key file only `client_email`, `private_key` and `private_key_id` are read, and `type` has to be
`service_account`. The token is always asked for at `oauth2.googleapis.com`: the `token_uri` of the file is
ignored, or whoever pastes a key would choose an address the server calls. Each operation gets a token by a
signed JWT, and the adapter keeps none.

`CheckConnection` lists one user list. The API tells no name of the account.

The adapter takes `catalog.Options.HTTPClient`, sends nothing to other than `oauth2.googleapis.com` and
`datamanager.googleapis.com`, follows no redirect and reads at most 4 MiB of an answer. Of a refusal it reads
the status and the reasons, and nothing of its text.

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

Logo: [source](https://avatars.githubusercontent.com/u/4551618?s=128&v=4)
