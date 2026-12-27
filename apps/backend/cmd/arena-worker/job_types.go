package main

import (
	"github.com/abhteam/arena_new/apps/backend/internal/platform/adminnotify"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/allpaylinkcancel"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/allpayreconcile"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/allpayrefundsweep"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/analytics"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/authemail"
	billingcollect "github.com/abhteam/arena_new/apps/backend/internal/platform/billing/collect"
	billingcredits "github.com/abhteam/arena_new/apps/backend/internal/platform/billing/credits"
	billingorgmodules "github.com/abhteam/arena_new/apps/backend/internal/platform/billing/orgmodulecharge"
	billingrate "github.com/abhteam/arena_new/apps/backend/internal/platform/billing/rate"
	billingreconcile "github.com/abhteam/arena_new/apps/backend/internal/platform/billing/reconcile"
	billingusage "github.com/abhteam/arena_new/apps/backend/internal/platform/billing/usage"
	billingwhitelabel "github.com/abhteam/arena_new/apps/backend/internal/platform/billing/whitelabelcharge"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/cartreminder"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/contactform"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/conversions"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/delivery"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/disputes"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/doorreminder"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/eventwatch"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/guestlist"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/guestlistteam"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/holdclose"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/idempotency"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/jobretention"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/latepayment"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/marketing"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/mytickets"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/onboarding"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/opswatchdog"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/ordering"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/paymentdomains"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/paymentrecover"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/paymentunconfirmed"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/referral"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/reservationexpiry"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/salesalert"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/salesubscribe"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/scannerapp"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/scanreport"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/sessionchange"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shopsub"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/tierchain"
	venueplangenerate "github.com/abhteam/arena_new/apps/backend/internal/platform/venueplan/generate"
)

// periodicJobTypes are the self-scheduling jobs this process seeds at start
// under cfg. ops.watchdog alerts when one of them has no pending or running
// row. A new periodic job goes here and into seedPeriodicJobs (TestPeriodicJobs_SurviveFailures compares
// the list with what the handlers really schedule).
func periodicJobTypes(cfg *config.Config) []string {
	types := []string{
		allpaylinkcancel.JobType,
		allpayreconcile.JobType,
		allpayrefundsweep.JobType,
		analytics.PartitionsJobType,
		analytics.RollupJobType,
		analytics.UXDigestJobType,
		cartreminder.JobTypeSweep,
		contactform.PurgeJobType,
		conversions.JobType,
		delivery.JobTypeRedeliverSweep,
		disputes.JobWatch,
		doorreminder.JobType,
		eventwatch.JobType,
		guestlist.JobType,
		guestlistteam.JobType,
		holdclose.JobType,
		holdclose.PurgeJobType,
		idempotency.CleanupJobType,
		jobretention.JobType,
		onboarding.JobTypeSweep,
		opswatchdog.JobType,
		ordering.ExpireSweepJobType,
		paymentdomains.JobSweep,
		paymentrecover.JobType,
		paymentunconfirmed.JobType,
		referral.JobTypeSweep,
		refunds.JobType,
		reservationexpiry.JobType,
		salesalert.JobType,
		scanreport.JobType,
		shop.JobType,
		shop.LinkedShopSweepJobType,
		shopsub.JobCycleSweep,
		tierchain.JobType,
		venueplangenerate.JobTypeSweep,
	}
	if !cfg.BillingCollectSince.IsZero() {
		types = append(types,
			billingcollect.JobType,
			billingcredits.ExpireJobType,
			billingorgmodules.JobType,
			billingrate.JobType,
			billingreconcile.JobType,
			billingusage.JobType,
			billingwhitelabel.JobType,
		)
	}
	return types
}

// letterJobTypes are the jobs that send a letter to a person; ops.watchdog
// counts the ones that keep failing. report.deliver is missing on purpose: this
// process registers no handler for it, so its failures say nothing about mail.
func letterJobTypes() []string {
	return []string{
		adminnotify.JobTypeEmail,
		authemail.JobTypeBotInvitationEmail,
		authemail.JobTypeEmailVerification,
		authemail.JobTypeOnboardingEmail,
		authemail.JobTypeOrgAddedEmail,
		authemail.JobTypePasswordResetEmail,
		cartreminder.JobTypeEmail,
		contactform.JobType,
		delivery.JobType,
		delivery.JobTypeInvitationCancelEmail,
		disputes.JobSendEmail,
		latepayment.JobTypeDateCancelledEmail,
		latepayment.JobTypeEmail,
		latepayment.JobTypeOrganizerNotice,
		marketing.JobTypeConfirmEmail,
		mytickets.JobTypeLinkEmail,
		referral.JobTypeCashbackEmail,
		referral.JobTypeOrganizerEmail,
		referral.JobTypeReversalEmail,
		refunds.JobTypeBuyerEmail,
		scannerapp.JobTypePassEmail,
		refunds.JobTypeScannedAlertEmail,
		salesalert.JobTypeAlertEmail,
		salesubscribe.JobTypeConfirmEmail,
		salesubscribe.JobTypeOpenEmail,
		sessionchange.JobTypeChangeEmail,
		shop.JobTypeOrderEmail,
		shopsub.JobEmail,
	}
}
