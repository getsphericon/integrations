# Telegram

Use a dedicated bot. Verify the bot identity on token rotation and check webhook ownership
before releasing a binding. The caller stores the webhook secret and routes verified updates
to the correct conversation. See [Telegram setup](https://getsphericon.com/docs/integrations/telegram).

## Deployment option

`telegram.apiURL`: an HTTP(S) base URL for an operator-run Bot API server, in place of Telegram's public one.

Logo: [source](https://telegram.org/img/apple-touch-icon.png)
