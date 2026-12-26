# VK Ads

`providers/vkads` is a Data source of the leads people leave in the lead forms of a VK Ads account. The
account has keys of its own, a client ID (`clientId`) and a client secret (`clientSecret`), which VK gives
on a request under Settings, API access. The account is named by its client ID.

The adapter takes `catalog.Options.HTTPClient`, sends the keys and the token to `ads.vk.ru` only, follows no
redirect and reads at most 4 MiB of an answer. It reads the status of a refusal and nothing of its text.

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

- **A lead may have a phone and no email**: a form asks for a name and a phone by default. A Russian
  mobile number typed as `89…` or `79…` is read as `+79…`; one of no known country is left out, and so is an
  email address that is none. A lead with neither an email nor a phone that can be read is `skipped`.
- **Times are Moscow time**, which VK Ads names as the zone of any time without one
  ([Overview](https://ads.vk.ru/en/doc/api/info/Overview)).
- **Consent is not reported.** A form holds an agreement to process personal data, not one to receive
  marketing.
- VK Ads limits the requests of a user per second, hour and day, by limits it does not publish. A page at
  the limit is `THROTTLED`.

## Not checked against a live account

These were taken from VK's documentation, which shows no full example of a lead:

- That a refused token request at the limit of five is the only one answered with 403. An account whose
  access to the API was withdrawn may be told that it is at the limit.
- What a lead of an account that may not read leads is answered with; 403 is expected.
- Whether a test lead sent from the form's page is listed beside the others. Nothing in a lead marks one.

## Left out

- Leads of an agency's clients, which take a token of each client.
- Audiences and the statuses of conversions.

Logo: [source](https://ads.vk.ru/apple-touch-icon.png)
