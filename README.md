# server
## Build
```
go build .
```
## Run
First export the following environment variables:
```
LISTEN_ADDRESS="<host>:<port>"

FCM_KEY=<Your FCM key to send notifications>

LND_ADDRESS="<host>:<port>"
LND_CERT="-----BEGIN CERTIFICATE-----\\n<certificate content replacing each eol by \\n>\\n-----END CERTIFICATE-----\\n"
LND_MACAROON_HEX="<content of the macaroon file in hexadecimal>"
NETWORK=simnet #or testnet or mainnet

GOOGLE_CLOUD_SERVICE_FILE=<full path of the json file>
GOOGLE_CLOUD_IMAGES_BUCKET_NAME=<name>.appspot.com

REDIS_URL="127.0.0.1:6379"
REDIS_DB="6"

SPARKPOST_API_KEY=<api key>
CARD_NOTIFICATION_EMAIL=<email>
CARD_NOTIFICATION_NAME=<name>
CARD_NOTIFICATION_FROM=<email>
```

Then run:
```
./server
```

## Spark roster tokens
`POST /api/spark-roster-token` gives another Breez service a token for managing Breez's partner roster at Lightspark. It's disabled unless `SPARK_ROSTER_TOKEN_SECRET` is set, and callers send that secret as `Authorization: Bearer <secret>`. The reply is `{"token": "...", "expires_in": 300}`.

The tokens are signed with `JWT_PRIVATE_KEY`, which also signs the partner JWTs the SDK uses. They're minted here so that the other service never needs that key:
- There is one copy of the key to protect and replace.
- The service can't choose what a token allows. Its scope, subject and 5 minute lifetime are set here.
- If the service is compromised, change `SPARK_ROSTER_TOKEN_SECRET` on both sides. Tokens already handed out expire within 5 minutes, and the key doesn't have to be replaced.

A roster token still covers all of Breez's partners, and whoever has the secret can get one until it's changed. Restrict the path to the calling service where the deployment allows it, and only send the secret over TLS or a private network.
