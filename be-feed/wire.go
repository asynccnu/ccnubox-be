//go:generate wire
//go:build wireinject

package main

import (
	"github.com/asynccnu/ccnubox-be/be-feed/conf"
	"github.com/asynccnu/ccnubox-be/be-feed/cron"
	"github.com/asynccnu/ccnubox-be/be-feed/events"
	"github.com/asynccnu/ccnubox-be/be-feed/events/producer"
	"github.com/asynccnu/ccnubox-be/be-feed/grpc"
	"github.com/asynccnu/ccnubox-be/be-feed/ioc"
	"github.com/asynccnu/ccnubox-be/be-feed/repository/cache"
	"github.com/asynccnu/ccnubox-be/be-feed/repository/dao"
	"github.com/asynccnu/ccnubox-be/be-feed/service"
	"github.com/google/wire"
)

func InitApp() (*App, error) {
	wire.Build(
		conf.InitInfraConfig,
		conf.InitServerConf,

		grpc.NewFeedServiceServer,
		//feed服务
		service.NewPushService,
		service.NewFeedUserConfigService,
		service.NewMuxiOfficialMSGService,
		service.NewFeedEventService,
		service.NewPushDeliveryService,
		//dao层
		dao.NewFeedUserConfigDAO,
		dao.NewFeedEventDAO,
		dao.NewUserFeedTokenDAO,
		dao.NewFeedFailEventDAO,
		dao.NewPushDeliveryDAO,
		//cache层一个
		cache.NewRedisFeedEventCache,
		//corn服务层三个
		cron.NewMuxiController,
		cron.NewHolidayController,
		cron.NewPushDeliveryController,
		cron.NewCron,
		//event消费者控制服务
		events.NewFeedEventConsumerHandler,
		//push服务,consumer服务,producer服务
		producer.NewInstrumentedSaramaProducer,

		ioc.InitConsumers,
		ioc.InitDB,
		ioc.InitRedis,
		ioc.InitEtcdClient,
		ioc.InitLogger,
		ioc.InitKafka,
		ioc.InitMetrics,
		ioc.InitMetricsServer,
		ioc.InitOTel,
		ioc.InitJPushClient,
		ioc.InitGRPCxKratosServer,
		NewApp,
	)
	return nil, nil
}
