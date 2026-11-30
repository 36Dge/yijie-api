package personalsms

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	api "github.com/alibabacloud-go/darabonba-openapi/v2/client"
	openapi "github.com/alibabacloud-go/darabonba-openapi/v2/utils"
	"github.com/alibabacloud-go/tea/dara"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Config hints concern routing metadata only. Neither an access key nor a
// recipient is put into the diagnostic output.
func templateFamily(code string) string {
	if code == "" {
		return "other"
	}
	if strings.HasPrefix(strings.ToUpper(code), "SMS_") {
		return "standard_sms"
	}
	for _, r := range code {
		if r < '0' || r > '9' {
			return "other"
		}
	}
	return "number_authentication_numeric"
}

// Diagnose is an attended operator action. GetCallerIdentity checks the
// signing credential without a recipient or a send; discard all identity data.
func Diagnose(c Config, out io.Writer) error {
	scheme := "default"
	if c.Scheme != "" {
		scheme = "custom"
	}
	delimited := strings.HasPrefix(c.Sign, "【") || strings.HasSuffix(c.Sign, "】")
	fmt.Fprintf(out, "SMS_CONFIG_CHECK template_family=%s registration_template=%t scheme=%s sign_has_brackets=%t\n", templateFamily(c.Template), c.Template == "100001", scheme, delimited)
	body, err := diagnosticRPC(c, "sts.aliyuncs.com", "GetCallerIdentity", "2015-04-01", nil)
	if err != nil {
		fmt.Fprintf(out, "SMS_IDENTITY_CHECK result=%s\n", providerFailureReason("", err))
		return ErrProvider
	}
	if body["AccountId"] == nil {
		fmt.Fprintln(out, "SMS_IDENTITY_CHECK result=invalid_response")
		return ErrProvider
	}
	fmt.Fprintln(out, "SMS_IDENTITY_CHECK result=valid")
	return nil
}

func diagnosticRPC(c Config, endpoint, action, version string, query map[string]*string) (map[string]any, error) {
	cli, err := api.NewClient(&openapi.Config{AccessKeyId: &c.ID, AccessKeySecret: &c.Secret, Endpoint: dara.String(endpoint), Protocol: dara.String("HTTPS"), RegionId: dara.String("cn-hangzhou")})
	if err != nil {
		return nil, err
	}
	options := runtimeOptions()
	options.NoProxy = dara.String(endpoint)
	response, err := cli.CallApi(&openapi.Params{Action: &action, Version: &version, Protocol: dara.String("HTTPS"), Pathname: dara.String("/"),
		Method: dara.String("POST"), AuthType: dara.String("AK"), Style: dara.String("RPC"), ReqBodyType: dara.String("formData"), BodyType: dara.String("json")}, &openapi.OpenApiRequest{Query: query}, options)
	if err != nil {
		return nil, err
	}
	body, ok := response["body"].(map[string]any)
	if !ok {
		return nil, ErrProvider
	}
	return body, nil
}

// AuditRecentSends is an explicit, read-only operator action. Only query the
// send API in a short window around each actual local dispatch. Ignore events
// without the same OutId, or the same access key and dispatch time if omitted.
func AuditRecentSends(ctx context.Context, c Config, db *pgxpool.Pool, out io.Writer) error {
	rows, err := db.Query(ctx, `SELECT id::text, issued_at FROM personal_sms_challenges
		WHERE issued_at > now()-interval '2 hours' AND EXISTS
		(SELECT 1 FROM personal_sms_identity_binding WHERE campaign=$1)
		ORDER BY issued_at DESC LIMIT 4`, c.Campaign)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var issued time.Time
		if err := rows.Scan(&id, &issued); err != nil {
			return err
		}
		query := map[string]*string{
			"LookupAttribute.1.Key": dara.String("ServiceName"), "LookupAttribute.1.Value": dara.String("Dypnsapi"),
			"LookupAttribute.2.Key": dara.String("EventName"), "LookupAttribute.2.Value": dara.String("SendSmsVerifyCode"),
			"StartTime":  dara.String(issued.UTC().Add(-5 * time.Second).Format(time.RFC3339)),
			"EndTime":    dara.String(issued.UTC().Add(15 * time.Second).Format(time.RFC3339)),
			"MaxResults": dara.String("50"),
		}
		body, err := diagnosticRPC(c, "actiontrail.cn-hangzhou.aliyuncs.com", "LookupEvents", "2020-07-06", query)
		if err != nil {
			fmt.Fprintf(out, "SMS_AUDIT_LOOKUP result=%s\n", providerFailureReason("", err))
			return ErrProvider
		}
		events, ok := body["Events"].([]any)
		if !ok {
			return ErrProvider
		}
		result := "no_matching_event"
		for _, raw := range events {
			event, _ := raw.(map[string]any)
			if event["eventName"] != "SendSmsVerifyCode" {
				continue
			}
			params, _ := event["requestParameters"].(map[string]any)
			outID, _ := params["OutId"].(string)
			if outID == "" {
				outID, _ = params["outId"].(string)
			}
			identity, _ := event["userIdentity"].(map[string]any)
			if outID != id && (outID != "" || identity["accessKeyId"] != c.ID) {
				continue
			}
			code, _ := event["errorCode"].(string)
			if code == "" {
				response, _ := event["responseElements"].(map[string]any)
				code, _ = response["Code"].(string)
			}
			result = "no_error_recorded"
			if code != "" && code != "OK" {
				result = providerFailureReason(code, nil) + " symbol=" + providerSymbol(code)
			}
			break
		}
		fmt.Fprintf(out, "SMS_AUDIT_EVENT local_time=%s result=%s\n", issued.Local().Format("15:04:05"), result)
		// LookupEvents has a two-requests-per-second limit.
		time.Sleep(550 * time.Millisecond)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return nil
}
