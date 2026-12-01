package personalsms

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"log"
	"net"
	"strings"

	openapi "github.com/alibabacloud-go/darabonba-openapi/v2/utils"
	sdk "github.com/alibabacloud-go/dypnsapi-20170525/v3/client"
	"github.com/alibabacloud-go/tea/dara"
	"github.com/google/uuid"
)

type Provider interface {
	Send(phone, outID string) error
	Verify(phone, outID, code string) (bool, error)
}
type Aliyun struct {
	client *sdk.Client
	config Config
}

func NewAliyun(c Config) (*Aliyun, error) {
	if e := c.validate(); e != nil {
		return nil, e
	}
	cli, e := sdk.NewClient(&openapi.Config{AccessKeyId: &c.ID, AccessKeySecret: &c.Secret, Endpoint: dara.String("dypnsapi.aliyuncs.com"), Protocol: dara.String("HTTPS"), RegionId: dara.String("cn-hangzhou")})
	if e != nil {
		return nil, errors.New("SMS service configuration unavailable")
	}
	return &Aliyun{cli, c}, nil
}
func runtimeOptions() *dara.RuntimeOptions {
	return &dara.RuntimeOptions{Autoretry: dara.Bool(false), MaxAttempts: dara.Int(1), ReadTimeout: dara.Int(8000), ConnectTimeout: dara.Int(4000), NoProxy: dara.String("dypnsapi.aliyuncs.com")}
}

var ErrProvider = errors.New("SMS provider outcome unavailable")

// reason is assigned in providerFailureReason, never from an SDK message.
type providerFailure struct {
	reason    string
	ambiguous bool
	requestID *uuid.UUID
}

func (f *providerFailure) Error() string { return ErrProvider.Error() }
func (f *providerFailure) Unwrap() error {
	if f.ambiguous {
		return ErrUnknown
	}
	switch f.reason {
	case "frequency_limit", "daily_limit":
		return ErrRate
	case "verification_failed":
		return ErrExpired
	case "recipient":
		return ErrInvalid
	case "access_key", "ram_permission", "sms_signature", "sms_template", "template_parameters",
		"sms_scheme", "service_not_enabled", "billing", "request_parameters", "service_busy":
		return ErrProvider
	default:
		return ErrUnknown
	}
}

// Only closed diagnostic categories and published symbols enter ordinary logs.
func providerCode(code string, err error) string {
	var sdkError interface{ GetCode() *string }
	if errors.As(err, &sdkError) && sdkError.GetCode() != nil {
		return *sdkError.GetCode()
	}
	return code
}

// Only published, content-free symbols may enter operator output. Do not
// echo an unrecognised Code: SDKs are also used for transport failures.
func providerSymbol(code string) string {
	symbol := strings.ToUpper(code)
	switch symbol {
	case "INVALID_PARAMETERS", "MOBILE_NUMBER_ILLEGAL", "BUSINESS_LIMIT_CONTROL", "FREQUENCY_FAIL", "FUNCTION_NOT_OPENED",
		"ISV.INVALID_PARAMETERS", "ISV.MOBILE_NUMBER_ILLEGAL", "ISV.BUSINESS_LIMIT_CONTROL", "BIZ.FREQUENCY",
		"ISP.UNKNOWN", "ISP.SYSTEM_ERROR", "ISV.ACCOUNT_NOT_EXISTS", "ISV.ACCOUNT_ABNORMAL",
		"ISV.PRODUCT_UNSUBSCRIBE", "ISV.PRODUCT_UN_SUBSCRIPT", "ISV.OUT_OF_SERVICE",
		"ISV.RAM_PERMISSION_DENY", "ISP.RAM_PERMISSION_DENY", "FORBIDDEN.RAM", "FORBIDDEN", "NOPERMISSION",
		"ENTITYNOTEXIST.SMSTEMPLATECODE", "ENTITYNOTEXIST.SMSSIGNNAME", "INVALIDPARAMETER.SMSTEMPLATECODE",
		"LIMITEXCEEDED.SMSCODE", "INVALIDVERSION", "INVALIDACTION", "INVALIDTIMESTAMP.EXPIRED",
		"SIGNATUREDOESNOTMATCH", "MISSINGPARAMETER", "INVALIDACCESSKEYID.NOTFOUND", "ACCESSDENIED":
		return symbol
	default:
		return "unlisted"
	}
}

func providerFailureReason(code string, err error) string {
	code = strings.ToUpper(providerCode(code, err))
	switch {
	case code == "BUSINESS_LIMIT_CONTROL":
		return "daily_limit"
	case code == "ISV.VALIDATEFAIL":
		return "verification_failed"
	case code == "ISP.QPS_LIMIT", code == "THROTTLING", strings.HasPrefix(code, "THROTTLING."):
		return "service_busy"
	case strings.Contains(code, "ACCESSKEY"), strings.Contains(code, "SIGNATUREDOESNOTMATCH"), strings.Contains(code, "INVALIDSECURITYTOKEN"):
		return "access_key"
	case strings.Contains(code, "FORBIDDEN"), strings.Contains(code, "ACCESSDENIED"), strings.Contains(code, "UNAUTHORIZED"), strings.Contains(code, "PERMISSION"):
		return "ram_permission"
	case strings.Contains(code, "TEMPLATEPARAM"), strings.Contains(code, "TEMPLATE_PARAM"):
		return "template_parameters"
	case strings.Contains(code, "TEMPLATE"):
		return "sms_template"
	case strings.Contains(code, "SIGNNAME"), strings.Contains(code, "SMS_SIGN"), strings.Contains(code, "SIGN_NAME"), strings.Contains(code, "ILLEGALSIGN"):
		return "sms_signature"
	case strings.Contains(code, "SCHEME"), strings.Contains(code, "SCENE"):
		return "sms_scheme"
	case strings.Contains(code, "UNSUBSCRI"), strings.Contains(code, "UN_SUBSCRI"), strings.Contains(code, "NOT_OPEN"), strings.Contains(code, "NOT_ACTIV"):
		return "service_not_enabled"
	case strings.Contains(code, "OUT_OF_SERVICE"), strings.Contains(code, "BALANCE"), strings.Contains(code, "ARREAR"):
		return "billing"
	case code == "FREQUENCY_FAIL", code == "BIZ.FREQUENCY", code == "ISV.BUSINESS_LIMIT_CONTROL", code == "LIMITEXCEEDED.SMSCODE":
		return "frequency_limit"
	case strings.Contains(code, "MOBILE"), strings.Contains(code, "PHONENUMBER"):
		return "recipient"
	case code == "INVALID_PARAMETERS", code == "ISV.INVALID_PARAMETERS":
		return "request_parameters"
	case code != "" && code != "OK":
		return "provider_error"
	}
	var certError *tls.CertificateVerificationError
	var networkError net.Error
	switch {
	case errors.As(err, &certError):
		return "provider_tls"
	case errors.As(err, &networkError) && networkError.Timeout():
		return "provider_timeout"
	case err != nil:
		return "provider_transport"
	default:
		return "provider_response"
	}
}

func reportProviderFailure(stage, code, message string, requestID *string, err error) error {
	code = providerCode(code, err)
	reason := providerFailureReason(code, err)
	ambiguous := reason == "provider_error"
	var serviceError interface{ GetMessage() *string }
	if errors.As(err, &serviceError) && serviceError.GetMessage() != nil {
		message = *serviceError.GetMessage()
	}
	var sdkErr *dara.SDKError
	if errors.As(err, &sdkErr) {
		message = dara.StringValue(sdkErr.Message)
		if sdkErr.Data != nil {
			var meta struct {
				RequestID string `json:"RequestId"`
			}
			if json.Unmarshal([]byte(*sdkErr.Data), &meta) == nil && meta.RequestID != "" {
				requestID = &meta.RequestID
			}
		}
	}
	if reason == "request_parameters" || reason == "provider_error" {
		reason = providerMessageHint(message, reason)
	}
	failure := &providerFailure{reason: reason, ambiguous: ambiguous}
	// Only the vendor's UUID-shaped correlation reference may be retained
	// with the expiring challenge for an attended Aliyun support lookup.
	if id := dara.StringValue(requestID); len(id) == 36 {
		if parsed, e := uuid.Parse(id); e == nil && parsed != uuid.Nil {
			failure.requestID = &parsed
		}
	}
	log.Printf("SMS_PROVIDER_DIAGNOSTIC stage=%s reason=%s symbol=%s", stage, reason, providerSymbol(code))
	return failure
}

// Some business errors have only a general Code. Match a routing field or
// a published error description locally and discard the entire message.
func providerMessageHint(message, fallback string) string {
	lower := strings.ToLower(message)
	switch {
	case strings.Contains(lower, "templateparam"), strings.Contains(lower, "模板参数"):
		return "template_parameters"
	case strings.Contains(lower, "signname"), strings.Contains(lower, "短信签名"):
		return "sms_signature"
	case strings.Contains(lower, "templatecode"), strings.Contains(lower, "短信模板"):
		return "sms_template"
	case strings.Contains(lower, "schemename"), strings.Contains(lower, "认证方案"):
		return "sms_scheme"
	case strings.Contains(lower, "欠费"), strings.Contains(lower, "余额不足"), strings.Contains(lower, "insufficient balance"):
		return "billing"
	case strings.Contains(lower, "未开通"), strings.Contains(lower, "not activated"):
		return "service_not_enabled"
	case strings.Contains(lower, "无权限"), strings.Contains(lower, "没有权限"), strings.Contains(lower, "not authorized"):
		return "ram_permission"
	default:
		return fallback
	}
}

func (a *Aliyun) schemeName() *string {
	if a.config.Scheme == "" {
		return nil // The PNVS API selects the account's default scheme.
	}
	return &a.config.Scheme
}

func (a *Aliyun) Send(phone, outID string) error {
	r, e := a.client.SendSmsVerifyCodeWithOptions(&sdk.SendSmsVerifyCodeRequest{
		PhoneNumber: dara.String(phone[3:]), CountryCode: dara.String("86"), SchemeName: a.schemeName(), SignName: &a.config.Sign, TemplateCode: &a.config.Template,
		TemplateParam: dara.String(`{"code":"##code##","min":"5"}`), CodeLength: dara.Int64(6), CodeType: dara.Int64(1),
		ReturnVerifyCode: dara.Bool(false), AutoRetry: dara.Int64(0), OutId: &outID,
	}, runtimeOptions())
	if e != nil || r == nil || r.Body == nil {
		return reportProviderFailure("send", "", "", nil, e)
	}
	if !dara.BoolValue(r.Body.Success) || dara.StringValue(r.Body.Code) != "OK" {
		return reportProviderFailure("send", dara.StringValue(r.Body.Code), dara.StringValue(r.Body.Message), r.Body.RequestId, nil)
	}
	return nil
}
func (a *Aliyun) Verify(phone, outID, code string) (bool, error) {
	r, e := a.client.CheckSmsVerifyCodeWithOptions(&sdk.CheckSmsVerifyCodeRequest{CountryCode: dara.String("86"), PhoneNumber: dara.String(phone[3:]), OutId: &outID, SchemeName: a.schemeName(), VerifyCode: &code}, runtimeOptions())
	if e != nil || r == nil || r.Body == nil {
		return false, reportProviderFailure("verify", "", "", nil, e)
	}
	if !dara.BoolValue(r.Body.Success) || dara.StringValue(r.Body.Code) != "OK" || r.Body.Model == nil {
		return false, reportProviderFailure("verify", dara.StringValue(r.Body.Code), dara.StringValue(r.Body.Message), nil, nil)
	}
	switch dara.StringValue(r.Body.Model.VerifyResult) {
	case "PASS":
		return true, nil
	case "UNKNOWN":
		return false, nil
	default:
		return false, &providerFailure{reason: "provider_response"}
	}
}
