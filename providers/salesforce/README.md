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

Logo: [source](https://avatars.githubusercontent.com/u/453694?v=4&s=192)
