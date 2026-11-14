#!/bin/sh
# Builds the Docker image, starts it with the Compose file users run, and exercises every
# built service through the AWS CLI, as a user would. It then restarts the container and
# checks the data survived. The container runs as it does for users: a non-root user, a
# read-only filesystem and no capabilities.
#
# Usage: docker-e2e.sh
#   NEXUS_IMAGE=<image>   test an existing image instead of building nexus:dev
set -eu
cd "$(dirname "$0")/.."

image=${NEXUS_IMAGE:-}
if [ -z "$image" ]; then
	image=nexus:dev
	docker build -q -t "$image" . >/dev/null
fi
project=nexus-e2e
compose() { NEXUS_IMAGE=$image docker compose -p "$project" -f deploy/compose.yaml "$@"; }

work=$(mktemp -d)
cleanup() {
	compose down -v >/dev/null 2>&1 || true
	rm -rf "$work"
}
trap cleanup EXIT INT TERM

compose up -d --wait >/dev/null 2>&1

# Dummy credentials, and an unusable proxy so that no call can reach real AWS by mistake.
export AWS_ACCESS_KEY_ID=test AWS_SECRET_ACCESS_KEY=test AWS_DEFAULT_REGION=us-east-1
export HTTPS_PROXY=http://127.0.0.1:9 HTTP_PROXY=http://127.0.0.1:9 NO_PROXY=localhost,127.0.0.1
# Path-style S3, which needs no wildcard DNS.
printf '[default]\ns3 =\n    addressing_style = path\n' >"$work/config"
export AWS_CONFIG_FILE="$work/config"
aws() { command aws --endpoint-url http://localhost:4750 --output json "$@"; }

passed=0
check() {
	name=$1
	shift
	if ! out=$("$@" 2>&1); then
		printf 'FAIL  %s\n%s\n' "$name" "$out" >&2
		exit 1
	fi
	passed=$((passed + 1))
	printf 'ok    %s\n' "$name"
}
# refuse runs a command that must fail with the error code given.
refuse() {
	name=$1 code=$2
	shift 2
	if out=$("$@" 2>&1) || ! printf '%s' "$out" | grep -q "$code"; then
		printf 'FAIL  %s: expected %s, got\n%s\n' "$name" "$code" "$out" >&2
		exit 1
	fi
	passed=$((passed + 1))
	printf 'ok    %s\n' "$name"
}
# expect fails unless a jq filter over the last output is true.
expect() {
	if ! printf '%s' "$out" | jq -e "$2" >/dev/null 2>&1; then
		printf 'FAIL  %s: expected %s in\n%s\n' "$1" "$2" "$out" >&2
		exit 1
	fi
}

echo "STS"
check "get-caller-identity" aws sts get-caller-identity
expect "account" '.Account == "000000000000"'

echo "IAM"
check "create-role" aws iam create-role --role-name app --assume-role-policy-document \
	'{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"lambda.amazonaws.com"},"Action":"sts:AssumeRole"}]}'
check "put-role-policy" aws iam put-role-policy --role-name app --policy-name read --policy-document \
	'{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":"*"}]}'
check "get-role" aws iam get-role --role-name app
expect "role arn" '.Role.Arn == "arn:aws:iam::000000000000:role/app"'
check "update-role" aws iam update-role --role-name app --description "runs the app" --max-session-duration 7200
check "tag-role" aws iam tag-role --role-name app --tags Key=team,Value=platform
check "list-role-tags" aws iam list-role-tags --role-name app
expect "role tags" '.Tags[0].Key == "team"'
check "create-policy" aws iam create-policy --policy-name app-boundary --policy-document \
	'{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:*","Resource":"*"}]}'
boundary=$(printf '%s' "$out" | jq -r .Policy.Arn)
check "create-policy-version" aws iam create-policy-version --policy-arn "$boundary" --set-as-default --policy-document \
	'{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":"*"}]}'
check "list-policy-versions" aws iam list-policy-versions --policy-arn "$boundary"
expect "two versions" '(.Versions | length) == 2 and .Versions[0].VersionId == "v2" and .Versions[0].IsDefaultVersion'
check "put-role-permissions-boundary" aws iam put-role-permissions-boundary --role-name app --permissions-boundary "$boundary"
check "list-entities-for-policy" aws iam list-entities-for-policy --policy-arn "$boundary"
expect "bounded role" '.PolicyRoles[0].RoleName == "app"'
refuse "boundary in use can't be deleted" DeleteConflict aws iam delete-policy --policy-arn "$boundary"
check "create-instance-profile" aws iam create-instance-profile --instance-profile-name app-servers
check "add-role-to-instance-profile" aws iam add-role-to-instance-profile --instance-profile-name app-servers --role-name app
check "get-instance-profile" aws iam get-instance-profile --instance-profile-name app-servers
expect "profile role" '.InstanceProfile.Roles[0].RoleName == "app"'
check "remove-role-from-instance-profile" aws iam remove-role-from-instance-profile --instance-profile-name app-servers --role-name app
check "delete-instance-profile" aws iam delete-instance-profile --instance-profile-name app-servers
check "create-service-linked-role" aws iam create-service-linked-role --aws-service-name elasticbeanstalk.amazonaws.com
expect "service role name" '.Role.RoleName == "AWSServiceRoleForElasticBeanstalk"'
refuse "service-linked role is protected" UnmodifiableEntity aws iam delete-role --role-name AWSServiceRoleForElasticBeanstalk
check "delete-service-linked-role" aws iam delete-service-linked-role --role-name AWSServiceRoleForElasticBeanstalk
check "create-open-id-connect-provider" aws iam create-open-id-connect-provider --url https://token.actions.githubusercontent.com --client-id-list sts.amazonaws.com
expect "provider arn" '.OpenIDConnectProviderArn == "arn:aws:iam::000000000000:oidc-provider/token.actions.githubusercontent.com"'
check "get-open-id-connect-provider" aws iam get-open-id-connect-provider --open-id-connect-provider-arn arn:aws:iam::000000000000:oidc-provider/token.actions.githubusercontent.com
expect "provider url" '.Url == "token.actions.githubusercontent.com" and .ClientIDList == ["sts.amazonaws.com"]'
refuse "provider URL must be HTTPS" InvalidInput aws iam create-open-id-connect-provider --url http://insecure.example.com
check "delete-open-id-connect-provider" aws iam delete-open-id-connect-provider --open-id-connect-provider-arn arn:aws:iam::000000000000:oidc-provider/token.actions.githubusercontent.com
printf '<md:EntityDescriptor xmlns:md="urn:oasis:names:tc:SAML:2.0:metadata" entityID="https://idp.example.com" validUntil="2030-01-01T00:00:00Z"><md:IDPSSODescriptor protocolSupportEnumeration="urn:oasis:names:tc:SAML:2.0:protocol"><md:Extensions>%s</md:Extensions></md:IDPSSODescriptor></md:EntityDescriptor>' \
	"$(printf 'MIIC%.0s' $(seq 1 250))" >"$work/saml.xml"
check "create-saml-provider" aws iam create-saml-provider --name Okta --saml-metadata-document "file://$work/saml.xml"
check "get-saml-provider" aws iam get-saml-provider --saml-provider-arn arn:aws:iam::000000000000:saml-provider/Okta
expect "metadata expiry" '.ValidUntil | startswith("2030-01-01")'
check "delete-saml-provider" aws iam delete-saml-provider --saml-provider-arn arn:aws:iam::000000000000:saml-provider/Okta
check "create-user" aws iam create-user --user-name ana
check "put-user-policy" aws iam put-user-policy --user-name ana --policy-name read --policy-document \
	'{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":"*"}]}'
check "update-user" aws iam update-user --user-name ana --new-user-name ana.lopez
check "list-user-policies" aws iam list-user-policies --user-name ana.lopez
expect "policy followed the rename" '.PolicyNames == ["read"]'
check "delete-user-policy" aws iam delete-user-policy --user-name ana.lopez --policy-name read
check "update-account-password-policy" aws iam update-account-password-policy --minimum-password-length 10 --require-numbers
check "create-login-profile" aws iam create-login-profile --user-name ana.lopez --password 'first-pass-1' --password-reset-required
refuse "weak password refused" PasswordPolicyViolation aws iam update-login-profile --user-name ana.lopez --password weak
check "get-login-profile" aws iam get-login-profile --user-name ana.lopez
expect "reset required" '.LoginProfile.PasswordResetRequired'
check "delete-login-profile" aws iam delete-login-profile --user-name ana.lopez
check "delete-account-password-policy" aws iam delete-account-password-policy
check "create-account-alias" aws iam create-account-alias --account-alias acme-dev
check "list-account-aliases" aws iam list-account-aliases
expect "alias" '.AccountAliases == ["acme-dev"]'
check "delete-account-alias" aws iam delete-account-alias --account-alias acme-dev
check "create-group" aws iam create-group --group-name analysts
check "add-user-to-group" aws iam add-user-to-group --group-name analysts --user-name ana.lopez
check "attach-group-policy" aws iam attach-group-policy --group-name analysts --policy-arn arn:aws:iam::aws:policy/ReadOnlyAccess
check "get-group" aws iam get-group --group-name analysts
expect "group member" '.Users[0].UserName == "ana.lopez"'
refuse "user in a group can't be deleted" DeleteConflict aws iam delete-user --user-name ana.lopez
check "remove-user-from-group" aws iam remove-user-from-group --group-name analysts --user-name ana.lopez
check "detach-group-policy" aws iam detach-group-policy --group-name analysts --policy-arn arn:aws:iam::aws:policy/ReadOnlyAccess
check "delete-group" aws iam delete-group --group-name analysts
check "delete-user" aws iam delete-user --user-name ana.lopez
check "assume-role" aws sts assume-role --role-arn arn:aws:iam::000000000000:role/app --role-session-name e2e
expect "session credentials" '.Credentials.AccessKeyId | startswith("ASIA")'

echo "SQS"
check "create-queue" aws sqs create-queue --queue-name orders
queue=$(printf '%s' "$out" | jq -r .QueueUrl)
check "send-message" aws sqs send-message --queue-url "$queue" --message-body '{"id":1}'
check "receive-message" aws sqs receive-message --queue-url "$queue"
expect "message body" '.Messages[0].Body == "{\"id\":1}"'
receipt=$(printf '%s' "$out" | jq -r '.Messages[0].ReceiptHandle')
check "delete-message" aws sqs delete-message --queue-url "$queue" --receipt-handle "$receipt"
check "send-message with attributes" aws sqs send-message --queue-url "$queue" --message-body resize \
	--message-attributes '{"kind":{"DataType":"String","StringValue":"image"},"size":{"DataType":"Number","StringValue":"42"}}'
expect "attribute checksum" '.MD5OfMessageAttributes | length == 32'
check "send-message-batch" aws sqs send-message-batch --queue-url "$queue" \
	--entries '[{"Id":"a","MessageBody":"one"},{"Id":"b","MessageBody":"two","DelaySeconds":901}]'
expect "batch results" '(.Successful | length) == 1 and .Failed[0].Id == "b"'
check "receive with attributes" aws sqs receive-message --queue-url "$queue" --max-number-of-messages 10 \
	--message-attribute-names All --message-system-attribute-names All
expect "attributes returned" '(.Messages | length) == 2 and .Messages[0].MessageAttributes.kind.StringValue == "image" and .Messages[0].Attributes.ApproximateReceiveCount == "1"'
first=$(printf '%s' "$out" | jq -r '.Messages[0].ReceiptHandle')
second=$(printf '%s' "$out" | jq -r '.Messages[1].ReceiptHandle')
check "change-message-visibility" aws sqs change-message-visibility --queue-url "$queue" --receipt-handle "$first" --visibility-timeout 300
check "delete-message-batch" aws sqs delete-message-batch --queue-url "$queue" \
	--entries '[{"Id":"a","ReceiptHandle":"'"$first"'"},{"Id":"b","ReceiptHandle":"'"$second"'"}]'
expect "both deleted" '(.Successful | length) == 2'
refuse "visibility of a deleted message" InvalidParameterValue aws sqs change-message-visibility --queue-url "$queue" --receipt-handle "$first" --visibility-timeout 10
check "create-queue for dead letters" aws sqs create-queue --queue-name orders-dlq
dlq=$(printf '%s' "$out" | jq -r .QueueUrl)
check "set-queue-attributes" aws sqs set-queue-attributes --queue-url "$queue" --attributes \
	'{"VisibilityTimeout":"90","RedrivePolicy":"{\"deadLetterTargetArn\":\"arn:aws:sqs:us-east-1:000000000000:orders-dlq\",\"maxReceiveCount\":3}"}'
check "get-queue-attributes" aws sqs get-queue-attributes --queue-url "$queue" --attribute-names All
expect "attributes" '.Attributes.VisibilityTimeout == "90" and .Attributes.QueueArn == "arn:aws:sqs:us-east-1:000000000000:orders"'
check "list-dead-letter-source-queues" aws sqs list-dead-letter-source-queues --queue-url "$dlq"
expect "dead-letter sources" '.queueUrls == ["'"$queue"'"]'
refuse "attribute out of range" InvalidAttributeValue aws sqs set-queue-attributes --queue-url "$queue" --attributes VisibilityTimeout=99999
check "tag-queue" aws sqs tag-queue --queue-url "$queue" --tags team=payments
check "list-queue-tags" aws sqs list-queue-tags --queue-url "$queue"
expect "tags" '.Tags.team == "payments"'
check "untag-queue" aws sqs untag-queue --queue-url "$queue" --tag-keys team
check "add-permission" aws sqs add-permission --queue-url "$queue" --label partner --aws-account-ids 222222222222 --actions SendMessage
check "remove-permission" aws sqs remove-permission --queue-url "$queue" --label partner
check "delete-queue for dead letters" aws sqs delete-queue --queue-url "$dlq"
check "create FIFO queue" aws sqs create-queue --queue-name payments.fifo --attributes FifoQueue=true,ContentBasedDeduplication=true
fifo=$(printf '%s' "$out" | jq -r .QueueUrl)
check "send to FIFO queue" aws sqs send-message --queue-url "$fifo" --message-body charge-1 --message-group-id alice
seq=$(printf '%s' "$out" | jq -r .SequenceNumber)
check "duplicate is dropped" aws sqs send-message --queue-url "$fifo" --message-body charge-1 --message-group-id alice
expect "same sequence" '.SequenceNumber == "'"$seq"'"'
refuse "FIFO send needs a group" MissingParameter aws sqs send-message --queue-url "$fifo" --message-body x
check "receive from FIFO queue" aws sqs receive-message --queue-url "$fifo" --message-system-attribute-names MessageGroupId SequenceNumber
expect "group and sequence" '.Messages[0].Attributes.MessageGroupId == "alice" and .Messages[0].Attributes.SequenceNumber == "'"$seq"'"'
check "delete FIFO queue" aws sqs delete-queue --queue-url "$fifo"
check "create-queue for redrive" aws sqs create-queue --queue-name mail-dlq
mail_dlq=$(printf '%s' "$out" | jq -r .QueueUrl)
check "create-queue with a redrive policy" aws sqs create-queue --queue-name mail --attributes \
	'{"VisibilityTimeout":"0","RedrivePolicy":"{\"deadLetterTargetArn\":\"arn:aws:sqs:us-east-1:000000000000:mail-dlq\",\"maxReceiveCount\":1}"}'
mail=$(printf '%s' "$out" | jq -r .QueueUrl)
check "send for redrive" aws sqs send-message --queue-url "$mail" --message-body welcome
check "receive once" aws sqs receive-message --queue-url "$mail"
check "next receive moves it to the dead-letter queue" aws sqs receive-message --queue-url "$mail"
check "start-message-move-task" aws sqs start-message-move-task --source-arn arn:aws:sqs:us-east-1:000000000000:mail-dlq
check "move task completes" sh -c "for i in 1 2 3 4 5 6 7 8 9 10; do aws --endpoint-url http://localhost:4750 --output json sqs list-message-move-tasks \
	--source-arn arn:aws:sqs:us-east-1:000000000000:mail-dlq | grep -q COMPLETED && exit 0; sleep 1; done; exit 1"
check "message is back" aws sqs receive-message --queue-url "$mail"
expect "redriven" '.Messages[0].Body == "welcome"'
check "delete redrive source" aws sqs delete-queue --queue-url "$mail"
check "delete redrive dead letters" aws sqs delete-queue --queue-url "$mail_dlq"

echo "DynamoDB"
check "create-table" aws dynamodb create-table --table-name orders --billing-mode PAY_PER_REQUEST \
	--attribute-definitions AttributeName=customer,AttributeType=S AttributeName=id,AttributeType=N \
	--key-schema AttributeName=customer,KeyType=HASH AttributeName=id,KeyType=RANGE \
	--stream-specification StreamEnabled=true,StreamViewType=NEW_AND_OLD_IMAGES
check "put-item" aws dynamodb put-item --table-name orders --item '{"customer":{"S":"ana"},"id":{"N":"1"},"total":{"N":"42.50"}}'
check "update-item" aws dynamodb update-item --table-name orders --key '{"customer":{"S":"ana"},"id":{"N":"1"}}' \
	--update-expression "SET total = total + :x" --expression-attribute-values '{":x":{"N":"7.5"}}' --return-values ALL_NEW
expect "updated total" '.Attributes.total.N == "50"'
check "query" aws dynamodb query --table-name orders --key-condition-expression "customer = :c" \
	--expression-attribute-values '{":c":{"S":"ana"}}'
expect "query count" '.Count == 1'
check "execute-statement" aws dynamodb execute-statement --statement "SELECT * FROM orders WHERE customer = 'ana'"
expect "PartiQL result" '.Items | length == 1'
check "describe-stream" aws dynamodbstreams list-streams --table-name orders
expect "stream" '.Streams | length == 1'

echo "S3"
check "create-bucket" aws s3api create-bucket --bucket photos
head -c 20971520 /dev/urandom >"$work/big.bin"
printf 'meow' >"$work/cat.txt"
# The CLI uploads files over 8 MB in parts, so this exercises multipart uploads.
check "cp large file (multipart)" aws s3 cp "$work/big.bin" s3://photos/videos/big.bin
check "cp small file" aws s3 cp "$work/cat.txt" s3://photos/cat.txt --content-type text/plain --metadata color=black
check "head-object" aws s3api head-object --bucket photos --key videos/big.bin
expect "multipart ETag" '.ETag | test("-[0-9]+\"$")'
check "list-objects-v2" aws s3api list-objects-v2 --bucket photos --delimiter /
expect "listing" '(.Contents | length == 1) and (.CommonPrefixes[0].Prefix == "videos/")'
check "copy-object" aws s3api copy-object --bucket photos --key copy.txt --copy-source photos/cat.txt
check "get-object range" aws s3api get-object --bucket photos --key cat.txt --range bytes=1-2 "$work/range.txt"
[ "$(cat "$work/range.txt")" = "eo" ] || { echo "FAIL  range contents: $(cat "$work/range.txt")" >&2; exit 1; }

check "put-bucket-tagging" aws s3api put-bucket-tagging --bucket photos --tagging 'TagSet=[{Key=team,Value=media}]'
check "get-bucket-tagging" aws s3api get-bucket-tagging --bucket photos
expect "bucket tag" '.TagSet == [{"Key":"team","Value":"media"}]'
check "put-object-tagging" aws s3api put-object-tagging --bucket photos --key cat.txt --tagging 'TagSet=[{Key=animal,Value=cat}]'
check "get-object-tagging" aws s3api get-object-tagging --bucket photos --key cat.txt
expect "object tag" '.TagSet == [{"Key":"animal","Value":"cat"}]'
check "delete-object-tagging" aws s3api delete-object-tagging --bucket photos --key cat.txt
check "get-object-tagging after delete" aws s3api get-object-tagging --bucket photos --key cat.txt
expect "no object tags" '(.TagSet // []) == []'

check "get-public-access-block" aws s3api get-public-access-block --bucket photos
expect "public access blocked" '.PublicAccessBlockConfiguration.BlockPublicPolicy == true'
check "delete-public-access-block" aws s3api delete-public-access-block --bucket photos
check "put-bucket-encryption" aws s3api put-bucket-encryption --bucket photos --server-side-encryption-configuration \
	'{"Rules":[{"ApplyServerSideEncryptionByDefault":{"SSEAlgorithm":"aws:kms","KMSMasterKeyID":"alias/photos"}}]}'
check "put object with default encryption" aws s3api put-object --bucket photos --key secret.txt --body "$work/cat.txt"
expect "default encryption applied" '.ServerSideEncryption == "aws:kms" and .SSEKMSKeyId == "alias/photos"'
check "get-bucket-ownership-controls" aws s3api get-bucket-ownership-controls --bucket photos
expect "owner enforced" '.OwnershipControls.Rules[0].ObjectOwnership == "BucketOwnerEnforced"'
check "put-bucket-logging" aws s3api put-bucket-logging --bucket photos --bucket-logging-status \
	'{"LoggingEnabled":{"TargetBucket":"photos","TargetPrefix":"logs/"}}'
check "get-bucket-logging" aws s3api get-bucket-logging --bucket photos
expect "logging target" '.LoggingEnabled.TargetPrefix == "logs/"'
check "put-bucket-request-payment" aws s3api put-bucket-request-payment --bucket photos --request-payment-configuration Payer=Requester
check "get-bucket-request-payment" aws s3api get-bucket-request-payment --bucket photos
expect "requester pays" '.Payer == "Requester"'
check "get-bucket-acl" aws s3api get-bucket-acl --bucket photos
expect "owner has full control" '(.Grants | length == 1) and .Grants[0].Permission == "FULL_CONTROL" and .Grants[0].Grantee.Type == "CanonicalUser"'
check "put-object-acl" aws s3api put-object-acl --bucket photos --key cat.txt --acl bucket-owner-full-control
check "get-object-acl" aws s3api get-object-acl --bucket photos --key cat.txt
expect "object owner" '.Grants[0].Grantee.ID == .Owner.ID'
check "put-bucket-lifecycle-configuration" aws s3api put-bucket-lifecycle-configuration --bucket photos --lifecycle-configuration \
	'{"Rules":[{"ID":"tmp","Status":"Enabled","Filter":{"Prefix":"tmp/"},"Expiration":{"Days":1},"AbortIncompleteMultipartUpload":{"DaysAfterInitiation":1}}]}'
check "get-bucket-lifecycle-configuration" aws s3api get-bucket-lifecycle-configuration --bucket photos
expect "lifecycle rule" '.Rules[0].ID == "tmp" and .Rules[0].Expiration.Days == 1'
check "put-bucket-policy" aws s3api put-bucket-policy --bucket photos --policy \
	'{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":"*","Action":"s3:GetObject","Resource":"arn:aws:s3:::photos/*"}]}'
check "get-bucket-policy" aws s3api get-bucket-policy --bucket photos
expect "policy" '.Policy | fromjson | .Statement[0].Resource == "arn:aws:s3:::photos/*"'
check "get-bucket-policy-status" aws s3api get-bucket-policy-status --bucket photos
expect "public policy" '.PolicyStatus.IsPublic == true'
check "put-bucket-website" aws s3api put-bucket-website --bucket photos --website-configuration '{"IndexDocument":{"Suffix":"cat.txt"}}'
# A browser visits the website endpoint anonymously, naming the bucket in the host.
check "visit website" curl -sf -H 'Host: photos.s3-website.nexus.localhost' http://localhost:4750/
[ "$out" = "meow" ] || { echo "FAIL  website page: $out" >&2; exit 1; }

check "put-bucket-cors" aws s3api put-bucket-cors --bucket photos --cors-configuration \
	'{"CORSRules":[{"AllowedOrigins":["http://localhost:3000"],"AllowedMethods":["GET","PUT"],"AllowedHeaders":["*"]}]}'
check "get-bucket-cors" aws s3api get-bucket-cors --bucket photos
expect "CORS rule" '.CORSRules[0].AllowedOrigins == ["http://localhost:3000"]'
# A browser's preflight has no credentials. It must still reach the bucket's rules.
check "browser preflight" curl -sf -o /dev/null -D - -X OPTIONS http://localhost:4750/photos/cat.txt \
	-H 'Origin: http://localhost:3000' -H 'Access-Control-Request-Method: PUT'
printf '%s' "$out" | grep -qi '^access-control-allow-origin: http://localhost:3000' || { printf 'FAIL  preflight headers:\n%s\n' "$out" >&2; exit 1; }

check "put-bucket-versioning" aws s3api put-bucket-versioning --bucket photos --versioning-configuration Status=Enabled
check "put version 1" aws s3api put-object --bucket photos --key notes.txt --body "$work/cat.txt"
first=$(printf '%s' "$out" | jq -r .VersionId)
check "put version 2" aws s3api put-object --bucket photos --key notes.txt --body "$work/range.txt"
check "delete adds a marker" aws s3api delete-object --bucket photos --key notes.txt
expect "delete marker" '.DeleteMarker == true'
check "list-object-versions" aws s3api list-object-versions --bucket photos --prefix notes.txt
expect "two versions and a marker" '(.Versions | length == 2) and (.DeleteMarkers | length == 1)'
check "get an old version" aws s3api get-object --bucket photos --key notes.txt --version-id "$first" "$work/first.txt"
cmp -s "$work/cat.txt" "$work/first.txt" || { echo "FAIL  the old version's contents differ" >&2; exit 1; }

echo "S3 notifications to SQS"
check "create-queue for events" aws sqs create-queue --queue-name s3-events
events_queue=$(printf '%s' "$out" | jq -r .QueueUrl)
check "put-bucket-notification-configuration" aws s3api put-bucket-notification-configuration --bucket photos --notification-configuration \
	'{"QueueConfigurations":[{"QueueArn":"arn:aws:sqs:us-east-1:000000000000:s3-events","Events":["s3:ObjectCreated:*"],"Filter":{"Key":{"FilterRules":[{"Name":"prefix","Value":"inbox/"}]}}}]}'
check "upload to notify about" aws s3api put-object --bucket photos --key inbox/new.txt --body "$work/cat.txt"
# The test event comes first, then the upload's. Both arrive through the event bus.
check "receive the notifications" sh -c "for i in 1 2 3 4 5; do aws --endpoint-url http://localhost:4750 --output json sqs receive-message --queue-url '$events_queue' --max-number-of-messages 10 --wait-time-seconds 1; done"
printf '%s' "$out" | grep -q 'ObjectCreated:Put' && printf '%s' "$out" | grep -q 'inbox/new.txt' || { printf 'FAIL  notification:\n%s\n' "$out" >&2; exit 1; }
check "delete-queue for events" aws sqs delete-queue --queue-url "$events_queue"

echo "S3 replication"
# The loops don't use $name, which check sets.
for bucket in primary backup; do
	check "create-bucket $bucket" aws s3api create-bucket --bucket "$bucket"
	check "versioning $bucket" aws s3api put-bucket-versioning --bucket "$bucket" --versioning-configuration Status=Enabled
done
check "put-bucket-replication" aws s3api put-bucket-replication --bucket primary --replication-configuration \
	'{"Role":"arn:aws:iam::000000000000:role/replication","Rules":[{"Status":"Enabled","Priority":1,"Filter":{},"DeleteMarkerReplication":{"Status":"Disabled"},"Destination":{"Bucket":"arn:aws:s3:::backup"}}]}'
check "put object to replicate" aws s3api put-object --bucket primary --key doc.txt --body "$work/cat.txt"
replicated=$(printf '%s' "$out" | jq -r .VersionId)
# Replication is asynchronous, so the replica appears shortly after.
check "replica arrives" sh -c "for i in 1 2 3 4 5 6 7 8 9 10; do aws --endpoint-url http://localhost:4750 --output json s3api head-object --bucket backup --key doc.txt && exit 0; sleep 0.5; done; exit 1"
expect "same version, marked as a replica" '.VersionId == "'"$replicated"'" and .ReplicationStatus == "REPLICA"'
for bucket in primary backup; do
	check "list $bucket versions" aws s3api list-object-versions --bucket "$bucket"
	printf '%s' "$out" | jq -c '{Objects: [(.Versions // [])[], (.DeleteMarkers // [])[] | {Key, VersionId}], Quiet: true}' >"$work/delete.json"
	check "empty $bucket" aws s3api delete-objects --bucket "$bucket" --delete "file://$work/delete.json"
	check "delete-bucket $bucket" aws s3api delete-bucket --bucket "$bucket"
done

echo "S3 archives"
check "put archived object" aws s3api put-object --bucket photos --key archive/2019.txt --body "$work/cat.txt" --storage-class GLACIER
check "get-object-attributes" aws s3api get-object-attributes --bucket photos --key archive/2019.txt --object-attributes ObjectSize StorageClass
expect "attributes" '.ObjectSize == 4 and .StorageClass == "GLACIER"'
refuse "archived object can't be read" InvalidObjectState aws s3api get-object --bucket photos --key archive/2019.txt "$work/frozen.txt"
check "restore-object" aws s3api restore-object --bucket photos --key archive/2019.txt --restore-request '{"Days":1,"GlacierJobParameters":{"Tier":"Expedited"}}'
check "head shows the restore" aws s3api head-object --bucket photos --key archive/2019.txt
expect "restore under way" '.Restore == "ongoing-request=\"true\""'

echo "S3 annotations, encryption updates, torrents and ABAC"
printf 'approved' >"$work/review.txt"
check "put-object-annotation" aws s3api put-object-annotation --bucket photos --key secret.txt --annotation-name review --annotation-payload "$work/review.txt"
check "get-object-annotation" aws s3api get-object-annotation --bucket photos --key secret.txt --annotation-name review "$work/review-back.txt"
check "annotation round trip" cmp "$work/review.txt" "$work/review-back.txt"
check "list-object-annotations" aws s3api list-object-annotations --bucket photos --key secret.txt
expect "annotations" '.AnnotationCount == 1 and .Annotations[0].AnnotationName == "review"'
check "delete-object-annotation" aws s3api delete-object-annotation --bucket photos --key secret.txt --annotation-name review
refuse "deleted annotation is gone" NoSuchAnnotation aws s3api get-object-annotation --bucket photos --key secret.txt --annotation-name review "$work/gone.txt"
check "update-object-encryption" aws s3api update-object-encryption --bucket photos --key secret.txt \
	--object-encryption '{"SSEKMS":{"KMSKeyArn":"arn:aws:kms:us-east-1:000000000000:key/rotated"}}'
check "head shows the new key" aws s3api head-object --bucket photos --key secret.txt
expect "new key" '.ServerSideEncryption == "aws:kms" and .SSEKMSKeyId == "arn:aws:kms:us-east-1:000000000000:key/rotated"'
check "get-object-torrent" aws s3api get-object-torrent --bucket photos --key secret.txt "$work/secret.torrent"
check "torrent names the file" grep -q "4:name10:secret.txt" "$work/secret.torrent"
check "put-bucket-abac" aws s3api put-bucket-abac --bucket photos --abac-status Status=Enabled
check "get-bucket-abac" aws s3api get-bucket-abac --bucket photos
expect "abac on" '.AbacStatus.Status == "Enabled"'
refuse "bucket tags locked while ABAC is on" InvalidRequest aws s3api delete-bucket-tagging --bucket photos
check "put-bucket-abac off" aws s3api put-bucket-abac --bucket photos --abac-status Status=Disabled

check "put-bucket-metrics-configuration" aws s3api put-bucket-metrics-configuration --bucket photos --id all --metrics-configuration '{"Id":"all"}'
check "list-bucket-metrics-configurations" aws s3api list-bucket-metrics-configurations --bucket photos
expect "metrics configuration" '.MetricsConfigurationList[0].Id == "all"'

echo "S3 Object Lock"
check "create-bucket with Object Lock" aws s3api create-bucket --bucket vault --object-lock-enabled-for-bucket
check "put object under legal hold" aws s3api put-object --bucket vault --key record.txt --body "$work/cat.txt" --object-lock-legal-hold-status ON
held=$(printf '%s' "$out" | jq -r .VersionId)
check "get-object-legal-hold" aws s3api get-object-legal-hold --bucket vault --key record.txt
expect "legal hold" '.LegalHold.Status == "ON"'
refuse "locked version can't be deleted" AccessDenied aws s3api delete-object --bucket vault --key record.txt --version-id "$held"
check "lift legal hold" aws s3api put-object-legal-hold --bucket vault --key record.txt --legal-hold Status=OFF
check "delete the version" aws s3api delete-object --bucket vault --key record.txt --version-id "$held"
check "delete-bucket vault" aws s3api delete-bucket --bucket vault

echo "Restart"
compose restart >/dev/null 2>&1
compose up -d --wait >/dev/null 2>&1
check "object survives" aws s3 cp s3://photos/videos/big.bin "$work/back.bin"
cmp -s "$work/big.bin" "$work/back.bin" || { echo "FAIL  the downloaded file differs from the upload" >&2; exit 1; }
check "item survives" aws dynamodb get-item --table-name orders --key '{"customer":{"S":"ana"},"id":{"N":"1"}}'
expect "item" '.Item.total.N == "50"'
check "queue survives" aws sqs get-queue-url --queue-name orders
check "role survives" aws iam get-role --role-name app
check "bucket tags survive" aws s3api get-bucket-tagging --bucket photos
expect "bucket tag" '.TagSet[0].Value == "media"'
check "bucket policy survives" aws s3api get-bucket-policy --bucket photos
check "lifecycle survives" aws s3api get-bucket-lifecycle-configuration --bucket photos
check "bucket encryption survives" aws s3api get-bucket-encryption --bucket photos
expect "kms default" '.ServerSideEncryptionConfiguration.Rules[0].ApplyServerSideEncryptionByDefault.SSEAlgorithm == "aws:kms"'
check "delete-bucket-policy" aws s3api delete-bucket-policy --bucket photos

echo "Clean up"
check "rm recursive" aws s3 rm s3://photos --recursive
# A versioned bucket keeps versions and markers after rm, so delete each one.
check "list leftover versions" aws s3api list-object-versions --bucket photos
printf '%s' "$out" | jq -c '{Objects: [(.Versions // [])[], (.DeleteMarkers // [])[] | {Key, VersionId}], Quiet: true}' >"$work/delete.json"
check "delete-objects" aws s3api delete-objects --bucket photos --delete "file://$work/delete.json"
check "delete-bucket" aws s3api delete-bucket --bucket photos
check "delete-table" aws dynamodb delete-table --table-name orders
check "delete-queue" aws sqs delete-queue --queue-url "$queue"

printf '\nAll %d checks passed against the %s image.\n' "$passed" "$image"
