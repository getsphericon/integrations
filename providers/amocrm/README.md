# amoCRM

The account is its address (`domain`, on `amocrm.ru`, `amocrm.com` or `kommo.com`) and the long-lived
token of a private integration that its administrator creates (`accessToken`). The token expires on
the date chosen for it. `CheckConnection` returns the account's ID as `account_id`, and a read stops
when the token opens another account.

The `contacts` stream reads every contact in the order of the IDs, or those changed in a period in the
order of the change, 100 to a page, with the first email address, a phone number, the tags, the
owner's ID and the account's own fields. A field's property is its code or name with its ID, such as
`custom.position_1003`; a name in another alphabet becomes `field`. A text longer than 512 bytes is
left out, and so are files, values in parts and dates (`birthday`, `date`, `date_time`): amoCRM gives a
date as a Unix time and does not say at what time of which zone its day starts. A contact with neither
a first nor a last name gets its full name as the first one, unless that holds a digit or `@`. amoCRM
records no marketing consent or opt-out on a contact, so none is reported.

A contact's phone number is given in E.164 when it has a plus. Without one, eleven digits that begin with 7 or
8 are read as a number of Russia or Kazakhstan, and digits that begin with the code of Armenia, Azerbaijan,
Belarus, Georgia, Kyrgyzstan, Moldova, Tajikistan, Turkmenistan, Ukraine or Uzbekistan as a number of that
country. Any other is passed as typed, as is one with an extension or other text beside it, or one that cannot
exist. Of several numbers the first that can be read is taken, or else the first.

amoCRM pages by number, so each page is read with the one before it, which shows the contacts that
moved back when others left the list. A contact may come twice. The full read uses no filter. Reading
changes needs API filtering, an add-on of the subscription: without it such a read stops with
`SETUP_REQUIRED`. `CheckConnection` does not mark the stream for it, as that would refuse the full
import too.

The `deals` topic creates one webhook for added deals and changed stages, with a token of its own in
the address: the caller's secret of it, passed as `webhookToken` in `verification_settings`. The integration
needs access rights, setting webhooks through the API needs a plan that includes it, and on an ordinary
account amoCRM may ask to accept its terms on technical support before a private integration is connected.
amoCRM signs nothing: a delivery is checked by that token, only the deals' IDs are trusted, and
`ResolveNotification` reads each deal. It reports Deal Created, Deal Stage Changed, Deal Won and Deal Lost,
each about the deal's main contact. A move keeps the stage, pipeline and time the webhook gives. When the deal
has moved on before it is read, that move is not recorded: the later one is. The value is in the account's
currency. amoCRM waits two seconds for an answer and turns a webhook off after many failures; turning Deals
off and on restores it, and no stream recovers what was lost.

The won stage has the ID 142 in every pipeline. The
[webhook of a move](https://www.amocrm.ru/developers/content/crm_platform/webhooks-format) names the stage, the one before
(`old_status_id`) and `last_modified`, which dates a winning and is the same when the webhook is sent again. A move from 142 to
another stage tells that the deal left Won, and is reported even when the deal has moved on since. A move from 142 to 142 is
one between pipelines and no second winning; the first is reported also when the deal is read after that move. A webhook without `old_status_id` cannot tell that a deal left Won, and then
nothing says so. A deal added in stage 142 is won at its `created_at`, when the webhook names its stage. The amount is
the deal's budget (`price`) when it is read. A deleted deal is not reported as one that left Won.

amoCRM allows 7 requests a second for an integration and blocks an address that keeps going over, which
it answers with 403.

Logo: [source](https://avatars.githubusercontent.com/u/4352378?v=4&s=192)
