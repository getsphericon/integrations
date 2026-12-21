<!-- Generated from the adapter manifest by go generate. DO NOT EDIT. -->

# Example receive-only source

Receives signed customer activity from an external service.

## Setup

Register the receiving address in the sending service. Enter the same signing secret in both services.

### Customer activity

Enable activity notifications and send a sample delivery to verify setup.

## Callback contract

- Provider ID is `example-receive-only`
- Settings version is 1
- Request headers are X-Example-Signature

### Verification settings

```json
{
  "type": "object",
  "properties": {
    "secret": {
      "type": "string",
      "minLength": 1,
      "title": "Signing secret",
      "writeOnly": true
    }
  },
  "required": [
    "secret"
  ],
  "additionalProperties": false
}
```
