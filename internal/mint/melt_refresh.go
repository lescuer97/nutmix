package mint

import "github.com/lescuer97/nutmix/api/cashu"

func sameMeltSettlement(left, right cashu.MeltRequestDB) bool {
	return sameMeltReservationDetails(left, right) && left.State == right.State &&
		left.PaymentPreimage == right.PaymentPreimage && left.Melted == right.Melted && left.FeePaid == right.FeePaid
}

func sameMeltReservationDetails(left, right cashu.MeltRequestDB) bool {
	return left.Quote == right.Quote && left.CheckingId == right.CheckingId &&
		left.Request == right.Request && left.Unit == right.Unit &&
		left.Amount == right.Amount && left.AmountMsat == right.AmountMsat &&
		left.FeeReserve == right.FeeReserve && left.Expiry == right.Expiry &&
		left.SeenAt == right.SeenAt && left.Mpp == right.Mpp
}
