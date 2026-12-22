package connectmac

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

func TestRealAWSClientReleaseHostPreservesErrorCode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatalf("ParseForm() error = %v", err)
		}
		if got := r.Form.Get("Action"); got != "ReleaseHosts" {
			t.Fatalf("Action = %q, want ReleaseHosts", got)
		}
		w.Header().Set("Content-Type", "text/xml")
		_, _ = w.Write([]byte(`<ReleaseHostsResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/">
  <requestId>request-id</requestId>
  <unsuccessful>
    <item>
      <resourceId>h-1</resourceId>
      <error>
        <code>Client.InvalidHost.Occupied</code>
        <message>host is occupied</message>
      </error>
    </item>
  </unsuccessful>
</ReleaseHostsResponse>`))
	}))
	defer server.Close()

	client := RealAWSClient{ec2: ec2.NewFromConfig(aws.Config{
		Region:      "us-west-2",
		Credentials: credentials.NewStaticCredentialsProvider("access-key", "secret-key", ""),
	}, func(options *ec2.Options) {
		options.BaseEndpoint = aws.String(server.URL)
	})}
	id, err := client.ReleaseHost(context.Background(), "h-1")
	if id != "request-id" {
		t.Fatalf("request ID=%q", id)
	}
	if err == nil || !strings.Contains(err.Error(), "release host h-1: Client.InvalidHost.Occupied: host is occupied") {
		t.Fatalf("ReleaseHost() error = %v", err)
	}
	var apiErr interface {
		error
		ErrorCode() string
	}
	if !errors.As(err, &apiErr) {
		t.Fatalf("ReleaseHost() error = %T, want ErrorCode()", err)
	}
	if got := apiErr.ErrorCode(); got != "Client.InvalidHost.Occupied" {
		t.Fatalf("ErrorCode() = %q, want Client.InvalidHost.Occupied", got)
	}
}

func TestValidateReleaseHostOutput(t *testing.T) {
	tests := []struct {
		name string
		out  *ec2.ReleaseHostsOutput
		want string
		code string
	}{
		{name: "successful", out: &ec2.ReleaseHostsOutput{Successful: []string{"h-1"}}},
		{
			name: "occupied",
			out: &ec2.ReleaseHostsOutput{Unsuccessful: []ec2types.UnsuccessfulItem{{
				ResourceId: aws.String("h-1"),
				Error: &ec2types.UnsuccessfulItemError{
					Code:    aws.String("Client.InvalidHost.Occupied"),
					Message: aws.String("host is occupied"),
				},
			}}},
			want: "Client.InvalidHost.Occupied: host is occupied",
			code: "Client.InvalidHost.Occupied",
		},
		{name: "empty", out: &ec2.ReleaseHostsOutput{}, want: "did not confirm"},
		{
			name: "contradictory",
			out: &ec2.ReleaseHostsOutput{
				Successful:   []string{"h-1"},
				Unsuccessful: []ec2types.UnsuccessfulItem{{ResourceId: aws.String("h-1")}},
			},
			want: "contradictory",
		},
		{name: "nil", want: "did not confirm"},
		{name: "different successful host", out: &ec2.ReleaseHostsOutput{Successful: []string{"h-other"}}, want: "did not confirm"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validateReleaseHostOutput("h-1", test.out)
			if test.want == "" {
				if err != nil {
					t.Fatalf("validateReleaseHostOutput() error = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("validateReleaseHostOutput() error = %v, want containing %q", err, test.want)
			}
			if test.code != "" {
				var apiErr interface {
					error
					ErrorCode() string
				}
				if !errors.As(err, &apiErr) {
					t.Fatalf("validateReleaseHostOutput() error = %T, want ErrorCode()", err)
				}
				if got := apiErr.ErrorCode(); got != test.code {
					t.Fatalf("ErrorCode() = %q, want %q", got, test.code)
				}
			}
		})
	}
}

func TestHostReleaseAuditResponse(t *testing.T) {
	for _, tc := range []struct {
		status    int
		xml, want string
	}{
		{200, `<ReleaseHostsResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>req-success</requestId><successful><item>h-1</item></successful></ReleaseHostsResponse>`, "aws_request_id=req-success result=success"},
		{403, `<Response><Errors><Error><Code>UnauthorizedOperation</Code><Message>denied</Message></Error></Errors><RequestID>req-denied</RequestID></Response>`, "aws_request_id=req-denied result=failed error_code=UnauthorizedOperation"},
	} {
		var log []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/xml")
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(tc.xml))
		}))
		client := RealAWSClient{ec2: ec2.NewFromConfig(aws.Config{Region: "us-west-2", Credentials: credentials.NewStaticCredentialsProvider("key", "secret", "")}, func(o *ec2.Options) { o.BaseEndpoint = aws.String(server.URL) })}
		service := AWSService{Progress: func(line string) { log = append(log, line) }}
		err := service.requestHostRelease(context.Background(), client, DedicatedHostStatus{HostID: "h-1", State: "available"})
		server.Close()
		if (err != nil) != (tc.status != 200) || len(log) != 2 || !strings.Contains(log[0], "event=request") || !strings.Contains(log[1], tc.want) {
			t.Fatalf("log=%v err=%v", log, err)
		}
	}
}
