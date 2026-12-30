# Salesforce

The account is an external client app of the organization with the client credentials flow: its My
Domain (`domain`), `consumerKey` and `consumerSecret`. The app runs as a user the organization
chooses, and an import reads what that user may see. An adapter keeps no state, so each call opens a
session of its own. `CheckConnection` returns the organization's ID as `account_id`, and an import
stops when the app opens another organization.

The `contacts` and `leads` streams read every record, or those changed in a period, with a few of
Salesforce's own fields and the custom fields that hold one plain value, each under its API name, such
as `custom.Score__c`. A name longer than 40 characters, a long text area and a text longer than 512
bytes are left out. A converted lead goes on as the contact it became, in the `contacts` stream only, so
a caller that reads leads alone misses a later opt-out. Salesforce stamps a change before it is
committed, so a read of changes starts ten minutes before its period.

A record with Email Opt Out is `UNSUBSCRIBED`. An import stops with `SETUP_REQUIRED` when the user may
not read that field. To learn who agreed, name a checkbox of the organization's own in the stream's
`consentField` parameter: a checked one is `SUBSCRIBED`, an unchecked one is no answer, so clearing it
withdraws nothing. One of Salesforce's own, a formula and one checked by default are refused with
`SETUP_REQUIRED`. Salesforce keeps no time of either.

The `opportunities` stream tells what happens to opportunities: Deal Created, Deal Stage Changed, Deal Won and Deal
Lost, each about the contact of the [primary contact role](https://developer.salesforce.com/docs/atlas.en-us.object_reference.meta/object_reference/sforce_api_objects_opportunitycontactrole.htm)
(`IsPrimary`), named by email. It reads the changes every hour, from each changed opportunity's
[stage history](https://developer.salesforce.com/docs/atlas.en-us.object_reference.meta/object_reference/sforce_api_objects_opportunityhistory.htm),
so no webhook and no field history tracking is set up. A record of the history that changes the stage is one Event, at
the time of the record and with a message ID of the opportunity's and the record's ids, so a read repeats it alike.
The adding of an opportunity is named by the opportunity alone. Salesforce documents no history for one whose stage,
amount, probability and close date never changed, so without a record of the adding it is told from the opportunity's
own `CreatedDate`, and its own stage while that never changed. A read of changes starts 15 minutes before its period,
since Salesforce calls polling by `SystemModstamp` unsafe for transactions in flight
([help article 000391120](https://help.salesforce.com/s/articleView?id=000391120&type=1)).
Which stages win a deal is their [`IsWon`](https://developer.salesforce.com/docs/atlas.en-us.object_reference.meta/object_reference/sforce_api_objects_opportunitystage.htm),
never their name. A deal that goes from one won stage to another keeps its winning; one that is reopened or lost has
left Won, which is told also when nobody can be named. Anything else about an opportunity with no primary contact role,
or whose contact cannot be read or has no email, is ignored with that reason.

The amount is that of the history's record at the winning. An organization with several currencies gives each
opportunity's `CurrencyIsoCode`; for one with a single currency it is `features.defaultCurrencyIsoCode` of the
Connect REST API's [organization](https://developer.salesforce.com/docs/atlas.en-us.chatterapi.meta/chatterapi/connect_responses_organization.htm),
which the scope `api` [covers](https://help.salesforce.com/s/articleView?id=sf.remoteaccess_oauth_tokens_scopes.htm&type=5).
The check asks for it too.

What the history cannot tell:

- A deleted opportunity: its history is deleted with it, so a won deal that is deleted is never told as one that left Won.
- The order of changes within one second. They count as one, that of the last record id.
- A stage that was renamed or removed since. After a record of one, nothing says whether the deal was won: a winning
  stage that follows makes no winning, and another tells that it left Won, which changes nothing for a deal that was
  never won. A stage whose `IsWon` is changed is read by the new value, past records too.
- The stage an opportunity was added in, when the history has no record of the adding and the stage changed since.
  It is still told as won when every record holds its present stage, at the first of them; an earlier winning is not
  told. An opportunity added as won, without a history, that moves to another won stage is then told as won anew at that move, which ends the winning before.
- A contact role added later does not by itself count as a change of the opportunity, as far as Salesforce documents.
  Its Events come with the opportunity's next change.

### Rights and edition

The API is part of the Enterprise, Unlimited, Performance and Developer editions, and of
[some Professional Edition organizations](https://developer.salesforce.com/docs/atlas.en-us.api.meta/api/sforce_api_quickstart_intro.htm).
The user the app runs as needs the API Enabled permission and read access to:

- Contacts and Leads, with the fields to import and Email Opt Out;
- for opportunities: Opportunities with their Amount and Stage fields, and Contacts. The stage history and the contact
  roles follow the opportunity's access.

It reads only the opportunities that sharing shows that user, a private one only for its owner, those above them and
administrators, so give it a view of all the deals that should count. Without access to any of this the check answers
that won deals cannot be read, and the people are imported as before.

Logo: [source](https://avatars.githubusercontent.com/u/453694?v=4&s=192)
