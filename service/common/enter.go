package common

type ServiceGroup struct {
	AsyncService AsyncService
	AlertService AlertService
}

func NewServiceGroup() ServiceGroup {
	alert := NewAlertService()
	return ServiceGroup{
		AsyncService: NewAsyncService(alert),
		AlertService: alert,
	}
}
