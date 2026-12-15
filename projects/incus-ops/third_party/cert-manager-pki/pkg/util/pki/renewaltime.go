// Copied from github.com/cert-manager/cert-manager@v1.21.3 (925c22283de556172d48d96a165dc2fa27f7a6ff) pkg/util/pki/renewaltime.go; modified, see README.md.

/*
Copyright 2020 The cert-manager Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package pki

import (
	"time"
)

// incus-ops modification: RenewalTime and desiredRenewalTime take plain
// time.Duration and percentage values instead of metav1.Duration and
// *int32, and return time.Time instead of *metav1.Time. ACME renewal
// information (ARI) and cron renewal windows (CertificateRenewal) are
// removed; they need the cert-manager API types and a cron parser. A zero
// renewBefore or renewBeforePercentage means "not set".

// RenewalTime calculates renewal time for a certificate.
// If renewBefore is non-zero and less than the certificate's lifetime, renewal
// time will be the computed renewBefore period before expiry.
// If renewBeforePercentage is in the range (0,100), renewal time
// will be the computed period before expiry based on the renewBeforePercentage
// value and certificate lifetime.
// Default renewal time is 2/3 through certificate's lifetime.
func RenewalTime(notBefore, notAfter time.Time, renewBefore time.Duration, renewBeforePercentage int32) time.Time {
	// 1. Start calculation of desired renewal time based on renewBefore and renewBeforePercentage.
	// 1.1: Calculate how long before expiry a cert should be renewed
	actualDuration := notAfter.Sub(notBefore)

	actualRenewBefore := desiredRenewalTime(actualDuration, renewBefore, renewBeforePercentage)

	// 1.2: Calculate when a cert should be renewed
	// Truncate the renewal time to nearest second. This is important
	// because the renewal time also gets stored on Certificate's status
	// where it is truncated to the nearest second. We use the renewal time
	// from Certificate's status to determine when the Certificate will be
	// added to the queue to be renewed, but then re-calculate whether it
	// needs to be renewed _now_ using this function, so returning a
	// non-truncated value here would potentially cause Certificates to be
	// re-queued for renewal earlier than the calculated renewal time thus
	// causing Certificates to not be automatically renewed. See
	// https://github.com/cert-manager/cert-manager/pull/4399.
	return notAfter.Add(-1 * actualRenewBefore).Truncate(time.Second)
}

// desiredRenewalTime calculates how far before expiry a certificate should be renewed.
// If renewBefore is non-zero and less than the certificate's lifetime, renewal
// time will be the computed renewBefore period before expiry.
// If renewBeforePercentage is in the range (0,100), renewal time
// will be the computed period before expiry based on the renewBeforePercentage
// and actualDuration values.
// Default is 2/3 through certificate's lifetime.
func desiredRenewalTime(actualDuration time.Duration, renewBefore time.Duration, renewBeforePercentage int32) time.Duration {
	// If spec.renewBefore or spec.renewBeforePercentage was set (and is
	// valid) respect that. We don't want to prevent users from renewing
	// longer lived certs more frequently.
	if renewBefore > 0 && renewBefore < actualDuration {
		return renewBefore
	} else if renewBeforePercentage > 0 && renewBeforePercentage < 100 {
		// We cast to float64 to avoid an int overflow.
		//
		// This would happen because actualDuration is an int64 (nanoseconds),
		// actualDuration * pct is evaluated in int64 before the / 100, so
		// multiplying a large duration by up to 99 can exceed math.MaxInt64
		// and wrap to a negative/garbage value.
		return time.Duration(float64(actualDuration) * float64(renewBeforePercentage) / 100)
	}

	// Otherwise, default to renewing 2/3 through certificate's lifetime.
	return actualDuration / 3
}
