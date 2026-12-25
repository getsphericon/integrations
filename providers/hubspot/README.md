# HubSpot

The account is a HubSpot service key (`serviceKey`) with the scopes `crm.objects.contacts.read` and
`crm.schemas.contacts.read`. `CheckConnection` returns the Hub ID as `account_id`, which stays the
same when the key is rotated. The `contacts` stream reads every contact, or those changed in a
period, with the lifecycle stage, the owner's ID and the account's own properties. A text longer than
1,024 bytes is left out. A phone number in international format is preferred to one that is not, which
is returned as typed.

A contact who opted out of all email is `UNSUBSCRIBED`, with the time of the opt-out. To learn who
subscribed, name the subscription type that means marketing email in the stream's `subscriptionType`
parameter and add the scope `communication_preferences.read`. HubSpot answers for one contact at a
time, so such a page takes several seconds. A subscription that HubSpot records on a legitimate
interest or a contract is reported as no answer: the person did not give it.

Logo: [source](https://avatars.githubusercontent.com/u/326419?v=4&s=192)
