package personalsms

import (
	"errors"
	openapi "github.com/alibabacloud-go/darabonba-openapi/v2/utils"
	sdk "github.com/alibabacloud-go/dypnsapi-20170525/v3/client"
	"github.com/alibabacloud-go/tea/dara"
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

func (a *Aliyun) schemeName() *string {
	if a.config.Scheme == "" {
		return nil // The PNVS API selects the account's default scheme.
	}
	return &a.config.Scheme
}

func (a *Aliyun) Send(phone, outID string) error {
	r, e := a.client.SendSmsVerifyCodeWithOptions(&sdk.SendSmsVerifyCodeRequest{
		PhoneNumber: dara.String(phone[3:]), CountryCode: dara.String("86"), SchemeName: a.schemeName(), SignName: &a.config.Sign, TemplateCode: &a.config.Template,
		TemplateParam: dara.String(`{"code":"##code##","min":"5"}`), CodeLength: dara.Int64(6), CodeType: dara.Int64(1), Interval: dara.Int64(60),
		DuplicatePolicy: dara.Int64(1), ValidTime: dara.Int64(300), ReturnVerifyCode: dara.Bool(false), AutoRetry: dara.Int64(0), OutId: &outID,
	}, runtimeOptions())
	if e != nil || r == nil || r.Body == nil || !dara.BoolValue(r.Body.Success) || dara.StringValue(r.Body.Code) != "OK" {
		return ErrProvider
	}
	return nil
}
func (a *Aliyun) Verify(phone, outID, code string) (bool, error) {
	r, e := a.client.CheckSmsVerifyCodeWithOptions(&sdk.CheckSmsVerifyCodeRequest{CountryCode: dara.String("86"), PhoneNumber: dara.String(phone[3:]), OutId: &outID, SchemeName: a.schemeName(), VerifyCode: &code}, runtimeOptions())
	if e != nil || r == nil || r.Body == nil || !dara.BoolValue(r.Body.Success) || dara.StringValue(r.Body.Code) != "OK" || r.Body.Model == nil {
		return false, ErrProvider
	}
	return dara.StringValue(r.Body.Model.VerifyResult) == "PASS", nil
}
