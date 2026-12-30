# Magento and Adobe Commerce

The account is the store's base URL (`storeUrl`) and the four values of an integration: `consumerKey`,
`consumerSecret`, `accessToken` and `accessTokenSecret`, given the Orders (View), Credit Memos and
Customers resources. Magento has no read-only Customers resource; the adapter only reads. Requests are
signed with OAuth 1.0a (HMAC-SHA256), as an integration's token alone as a Bearer token is off by
default since 2.4.4. `CheckConnection` returns the normalized host and path of the address as
`account_id`. Adobe Commerce as a Cloud Service, which has no integrations, is not supported.

A member types the address, so the adapter takes `catalog.Options.AccountHTTPClient`, by default a
client that refuses private addresses. An answer that is not JSON, such as a firewall's or a maintenance
page, is read as temporarily unavailable. A 401 that names `%resources` is a missing resource, a 400 that
names the token length is a refused key, and any other 400 or a 404 is a store that needs setup.

The store is only read: Magento Open Source has no webhooks. Both streams read the records changed in a
period by `updated_at`, paged by entity id. A customer the store marks as subscribed to the newsletter
is reported `SUBSCRIBED`; otherwise no answer is reported, as Magento says the same of one who
unsubscribed and one who never subscribed. A change of the subscription alone does not move the
customer's `updated_at`, so only a full import sees a new subscription, and no import reports that
someone unsubscribed.

The `orders` stream reports each order whose money the store holds or held: paid in full, paid for all
that a cancellation left, or paid in part and then refunded. Its time is that of its creation, as the
order keeps none of payment. Amounts are in the store's base currency. The total is the money received,
with tax and shipping after discounts, and, in Adobe Commerce, what store credit and gift cards paid;
the lines are the units not canceled. Refunds are the credit memos in the refunded state, with their own
times. A configurable product is one line with the chosen variant's product id.

Logo: [source](https://avatars.githubusercontent.com/u/168457?s=128&v=4)
