# Bitrix24

The account is the address of an inbound webhook with the `crm` permission (`webhookUrl`), which holds
the secret and sees what its user sees. Only cloud accounts on a Bitrix24 domain are taken: a
self-hosted installation or an own domain is left out. `CheckConnection` returns the account's host as
`account_id`, so an account that is renamed is connected again. A webhook that was given an expiry
date stops working on it. The account needs a plan that includes the REST API.

The `contacts` stream reads the contacts of the general category, or those changed in a period, in the
order of their IDs, 50 to a request. It imports the first email address, a phone number, the owner's
ID, the source and type codes, and the account's own fields. A field's property is its label with the
end of its code, such as `custom.lead_source_044129`; renaming the field renames the property. The
options of a list are named, files are left out, and so is a text longer than 512 bytes. Bitrix24
records no marketing consent or opt-out on a contact, so none is reported.

A contact's phone number is given in E.164 when it has a plus. Without one, eleven digits that begin with 7 or
8 are read as a number of Russia or Kazakhstan, and digits that begin with the code of Armenia, Azerbaijan,
Belarus, Georgia, Kyrgyzstan, Moldova, Tajikistan, Turkmenistan, Ukraine or Uzbekistan as a number of that
country. Any other is passed as typed, as is one with an extension or other text beside it, or one that cannot
exist. Of several numbers the first that can be read is taken, or else the first.

Bitrix24 lets an inbound webhook subscribe to nothing, so the Member adds the outbound webhook by hand,
with the events `ONCRMDEALADD` and `ONCRMDEALUPDATE`, and saves its
`applicationToken` in the reception settings. Bitrix24 signs nothing: a delivery is checked by that
token, only the deal's ID and the event's time are taken from it, and `ResolveNotification` reads the
deal. It reports Deal Created, Deal Stage Changed, Deal Won and Deal Lost, each about the deal's
primary contact. A move to another pipeline from the deal form is not reported:
`ONCRMDEALMOVETOCATEGORY` can be subscribed to only from an application.

The event of an edit does not say what was edited, so an edit counts as a change of stage when the
event follows the deal's `MOVED_TIME` by 10 seconds at most. A second edit of the deal within that time
records the same change again, and a move whose event Bitrix24 queues for longer is not reported. The
stage is the one the deal has when it is read. Bitrix24 does not send a failed delivery again, and no
stream recovers it.

A stage whose [`STAGE_SEMANTIC_ID`](https://apidocs.bitrix24.com/api-reference/crm/deals/crm-deal-get.html) is `S` wins a
deal. The event does not say what stage the deal had before, so the adapter reads its
[stage history](https://apidocs.bitrix24.com/api-reference/crm/crm-stage-history-list.html), which needs no other permission.
There it finds when the deal was won, which dates the winning, and when it left Won, also when the event of that very
move was lost. A move from the won stage of one pipeline to that of another is no second winning, and does not hide the
first when the deal is read after it. Won deals need this history: when Bitrix24 refuses it, the Events are still
reported but say nothing of a winning or a leaving in `deal`, except for a deal added in a won stage and never moved.
`CheckConnection` reads it too, and says so by `PERMISSION_WON_DEALS_READ`. A failure that passes, or a history that
does not agree with the deal yet or has nothing of it, makes the read wait. The amount and the currency are those of the deal when it is
read. A deleted deal is not reported as one that left Won.

Logo: [source](https://avatars.githubusercontent.com/u/67741229?v=4&s=96), converted to PNG
