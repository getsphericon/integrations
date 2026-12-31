# HubSpot

The account is a HubSpot service key (`serviceKey`) with the scopes `crm.objects.contacts.read` and
`crm.schemas.contacts.read`, and [`crm.objects.deals.read`](https://developers.hubspot.com/docs/apps/developer-platform/build-apps/authentication/scopes)
for the `deals` stream. The calls of that stream are available in every HubSpot subscription, the free one too;
more than one pipeline or currency takes a paid one, and the adapter needs neither. `CheckConnection` returns the Hub ID as `account_id`, which stays the
same when the key is rotated. The `contacts` stream reads every contact, or those changed in a
period, with the lifecycle stage, the owner's ID and the account's own properties. A text longer than
1,024 bytes is left out. A phone number in international format is preferred to one that is not, which
is returned as typed.

A contact who opted out of all email is `UNSUBSCRIBED`, with the time of the opt-out. To learn who
subscribed, name the subscription type that means marketing email in the stream's `subscriptionType`
parameter and add the scope `communication_preferences.read`. HubSpot answers for one contact at a
time, so such a page takes several seconds. A subscription that HubSpot records on a legitimate
interest or a contract is reported as no answer: the person did not give it.

No address is `email_proven`: HubSpot does not document the API value of its status for a clicked double opt-in.

## Deals

The `deals` stream reads Deal Created, Deal Stage Changed, Deal Won and Deal Lost from the
[history](https://developers.hubspot.com/docs/api-reference/latest/crm/using-object-apis) of each deal's `dealstage`, so a
change made between two reads is not missed. It reads every deal, or those modified in a period, and returns
all the changes their histories hold, each named by the deal and its moment. A change is dated by the history, not
by the deal's `closedate` or `createdate`, which a user can set. It takes a service key and no webhook, which a
service key [cannot have](https://developers.hubspot.com/changelog/service-keys).

A stage is won when its [pipeline](https://developers.hubspot.com/docs/api-reference/latest/crm/pipelines/guide) gives it
the probability 1.0, and lost at 0.0, whatever it is called. A deal is won from the first won stage it enters until
it is in another, in any pipeline: that is one winning. The first stage that is not won takes it out of Won.

An event is about the deal's contact, who needs an email address. HubSpot names no primary contact of a deal
(only a [primary company](https://developers.hubspot.com/docs/api-reference/latest/crm/associations/associate-records/guide)),
so of several it is the one with the lowest ID. A deal without a contact, or whose contact has no email address, is
ignored with that reason, except that it left Won is still told.

The amount and the currency are the deal's `amount` and `deal_currency_code` at the time of the read, not of the
winning. A deal that names no currency in an account with
[one currency](https://developers.hubspot.com/docs/api-reference/latest/account/account-information/guide) is in it.
A read with `occurred_before` returns the changes before it.

What the history cannot tell:

- A deleted or archived deal is [in no search](https://developers.hubspot.com/docs/api-reference/latest/crm/search-the-crm),
  so it is not reported as having left Won.
- HubSpot keeps [20 values](https://knowledge.hubspot.com/properties/export-property-history) of a deal's property. Of a
  history that full, the oldest value says nothing: the deal's adding or a winning that old is not reported again,
  and one never read is lost.
- A stage is read as its pipeline describes it now. Changing a stage's probability changes what past moves say. A
  removed stage says nothing, and the deal may have been won in it. A move from one to a won stage is a change of
  stage alone, so a winning there that was never read is lost. A move from one to any other stage is told as leaving
  Won, which changes nothing for a deal that was never won.
- A winning ignored because its contact had no email address is not told later unless the deal changes.
- With several currencies in the account and none on the deal, no currency is given.
- Merging deals [gives the result a new ID](https://developers.hubspot.com/docs/api-reference/latest/crm/objects/deals/guide)
  unless the account preserves it, so a won deal that was merged can be reported as another winning.
- HubSpot says new and changed records [take a few moments](https://developers.hubspot.com/docs/api-reference/latest/crm/search-the-crm)
  to appear in a search.

Logo: [source](https://avatars.githubusercontent.com/u/326419?v=4&s=192)
