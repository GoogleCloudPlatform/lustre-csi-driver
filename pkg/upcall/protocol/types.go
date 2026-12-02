/*
Copyright 2026 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    https://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package protocol

// ActionType names one of the fixed operations the IPC server performs.
type ActionType string

const (
	ActionSetParam  ActionType = "set_param"
	ActionIamUpcall ActionType = "iam_upcall"

	// IamUpcallBinary is the name of the host symlink the kernel runs for IAM upcalls.
	IamUpcallBinary = "l_gssiam_upcall"
)

// SetParamRequest sets one Lustre parameter with "lctl set_param".
type SetParamRequest struct {
	// Name is the parameter name, for example "osc.*.max_dirty_mb".
	Name string `json:"name"`
	// Value is the value assigned to Name.
	Value string `json:"value"`
}

// IamUpcallRequest carries the arguments the kernel passed to the IAM upcall helper.
type IamUpcallRequest struct {
	Args []string `json:"args,omitempty"`
}

// Request is what the host proxy sends to the IPC server. Exactly one payload
// is set, and it is the one that Action names.
type Request struct {
	Action    ActionType        `json:"action"`
	SetParam  *SetParamRequest  `json:"setParam,omitempty"`
	IamUpcall *IamUpcallRequest `json:"iamUpcall,omitempty"`
}

// Response returns the command's exit status and output to the host proxy.
type Response struct {
	ExitCode int    `json:"exitCode"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	Error    string `json:"error,omitempty"`
}
