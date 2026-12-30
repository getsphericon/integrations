# VK Ads

`providers/vkads` is a Data source of the leads people leave in the lead forms of a VK Ads account, and
keeps audiences of the account in step with lists of people. The account has keys of its own, a client ID (`clientId`) and a client secret (`clientSecret`), which VK gives
on a request under Settings, API access. The account is named by its client ID.

The adapter takes `catalog.Options.HTTPClient` and sends the keys and the token to `ads.vk.ru` only. It reads
the status of a refusal and the codes of a refused list, and nothing of its text.

## Tokens

`OAuth` issues a token for the keys and refreshes it. A token works for a day
([Authorization](https://ads.vk.ru/en/doc/api/info/Authorization)). VK Ads allows five at a time for one
pair of a client and a user, whichever program asked for them, so a caller keeps one and refreshes it. At
the limit the answer is `SETUP_REQUIRED`. VK Ads can only revoke every token of the account at once, which
would stop the other programs that use the keys, so a revocation is `UNSUPPORTED`. A token nobody uses ends
after a month.

## Leads

The `leads` stream reads the [leads](https://ads.vk.ru/en/doc/api/resource/Leads), 50 a page, the oldest
first. VK Ads has no webhook for them, so the changes are read again every five minutes unless the caller
chooses otherwise. `CheckConnection` reads one lead.

A lead is an Identify with the person's email, phone and first name, and a Track `Lead Form Submitted` with
the same message ID, `lead:<id>`. The Track carries the ids of the lead, the form, the campaign, the ad
group and the ad, the form's name, `vkConversionId`, the birth date, the city, the social profile, and up to
50 answers by the text of their question. A question is cut at 100 characters and an answer at 200, and a
question asked again is numbered.

- **A lead may have a phone and no email**: a form asks for a name and a phone by default. A phone number is
  given in E.164 when it has a plus. Without one, eleven digits that begin with 7 or 8 are read as a number of
  Russia or Kazakhstan, and digits that begin with the code of Armenia, Azerbaijan, Belarus, Georgia,
  Kyrgyzstan, Moldova, Tajikistan, Turkmenistan, Ukraine or Uzbekistan as a number of that country. Any other
  is of no known country and is left out, as is one with an extension or other text beside it, or one that
  cannot exist, and so is an email address that is none. A lead with neither an email nor a phone that can be
  read is `skipped`.
- **Times are Moscow time**, which VK Ads names as the zone of any time without one
  ([Overview](https://ads.vk.ru/en/doc/api/info/Overview)).
- **Consent is not reported.** A form holds an agreement to process personal data, not one to receive
  marketing.
- VK Ads limits the requests of a user per second, hour and day, by limits it does not publish. A page at
  the limit is `THROTTLED`.

## Audiences

Ads name an [audience](https://ads.vk.ru/en/doc/api/resource/Segments), which VK's API calls a segment, and
the external ID is its ID. The people are in a
[list](https://ads.vk.ru/en/doc/api/resource/RemarketingUsersLists), which is a source of the audience. VK
can add people to a list and take them out of it, and cannot replace it.

- **A change uploads a new list** and puts it into the audience beside the one before. `ReadAdAudience`
  takes the old one out and deletes it once the new one is `ready`, so ads run on meanwhile. Until then the
  state is `PROCESSING`, and the people who left are still in the audience. A caller has to read the
  audience for a replacement to end.
- **A list is named** after the audience and the second it was made, `<name> #sync-<unix time>`. By that name the
  adapter finds a list that a lost answer or a failed call left behind. It goes with the first reading after the
  next replacement, or with the audience. Lists of other names and sources the owner added are left alone, and so
  is an audience of the same name that holds no list of the adapter's.
- **The newest list decides the state.** When it is gone from the audience, because the owner took it out or VK
  deleted it, the state is `FAILED` although the one before is still there.
- **A list takes 100 people** by [VK's help](https://ads.vk.ru/help/features/audiences_lists/user_lists), and
  2,000 lines by the page of its API. The adapter sends one of 100 or more. A shorter list, and one that VK
  refuses with `not_enough_ids`, deletes the audience, and the answer is `TOO_SMALL`.
- **An audience that a campaign uses cannot be deleted**, nor a list that a look-alike audience is built
  from. Both are `SETUP_REQUIRED`. Nothing is deleted while the audience itself is in use; the other lists of a
  deleted or replaced one go all the same.
- The type of a list is `human`, with the columns `email` and `phone`. An address is hashed in lowercase with
  its domain in ASCII, and a number as its digits with the country code. **The hash is MD5**, the only one
  VK takes of an address. VK advises plain addresses, by which it recognizes more people; the adapter sends
  hashes only.
- A list of more than 5,000,000 people or 128 MB, which is about two million people with both an address and
  a number, is `UNSUPPORTED`.

## Not checked against a live account

These were taken from VK's documentation, which shows no full example of a lead and none of a `human` list:

- That a refused token request at the limit of five is the only one answered with 403. An account whose
  access to the API was withdrawn may be told that it is at the limit.
- What a lead of an account that may not read leads is answered with; 403 is expected.
- Whether a test lead sent from the form's page is listed beside the others. Nothing in a lead marks one.
- That a `human` list takes hashes, as VK's help says of phones and addresses in general.
- That an audience takes a list VK has not processed yet, and that a list can be deleted at once after it was
  taken out of the audience. A refusal of the second is `SETUP_REQUIRED` until the next reading.
- How long VK processes a list, and what it answers when that fails: it documents no such status. The audience
  then stays `PROCESSING` until the next replacement.
- How many people an audience needs before ads are shown to it. `TOO_SMALL` is read only when VK recognized
  nobody.

## Left out

- Leads of an agency's clients, which take a token of each client.
- Look-alike audiences and the statuses of conversions.

Logo: [source](https://ads.vk.ru/apple-touch-icon.png)
