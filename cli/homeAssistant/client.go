package homeAssistant

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"halsecur/cli"
	"halsecur/cli/utils"
	"log"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/sirupsen/logrus"
)

const (
	qosAtLeastOnce = byte(1)
	MinTelePeriod  = 3 * time.Second
)

type HomeAssistanceMqttClient struct {
	ctx                    context.Context
	localMac               [6]byte
	deviceMac              [6]byte
	host                   string
	port                   int
	deviceUsername         string
	devicePassword         string
	token                  uint32
	lastLoginTime          time.Time
	autoTokenRefresh       bool
	mqttServerName         string
	mqttClientId           string
	mqttServerPort         int
	mqttServerTls          bool
	mqttServerTlsValidaton bool
	mqttBaseTopic          string
	mqttDeviceName         string
	mqttUserName           string
	mqttPassword           string
	mqttTelePeriod         time.Duration
	mqttTelePeriodFast     time.Duration
	devicePorts            []byte
	log                    *logrus.Logger
	mqttClient             mqtt.Client
	requestFastUpdate      time.Time
	doorStatusSupported    bool
	healthServerAddr       string
	startTime              time.Time
	httpServer             *http.Server
	healthMu               sync.RWMutex
	lastGatewaySuccess     *time.Time
	lastGatewayError       string
	lastGatewayErrorTime   *time.Time
}

func NewHomeAssistanceMqttClient(ctx context.Context, log *logrus.Logger, localMac [6]byte, deviceMac [6]byte, deviceUsername string, devicePassword string, host string, port int, token uint32, lastLoginTime time.Time, mqttServerName string, mqttClientId string,
	mqttServerPort int, mqttServerTls bool, mqttServerTlsValidaton bool, mqttBaseTopic string,
	mqttDeviceName string, mqttUserName string, mqttPassword string, mqttTelePeriod time.Duration, mqttTelePeriodFast time.Duration, devicePorts []byte, doorStatusSupported bool, autoTokenRefresh bool, healthServerAddr string) (*HomeAssistanceMqttClient, error) {

	ha := &HomeAssistanceMqttClient{
		ctx:                    ctx,
		localMac:               localMac,
		deviceMac:              deviceMac,
		deviceUsername:         deviceUsername,
		devicePassword:         devicePassword,
		host:                   host,
		port:                   port,
		token:                  token,
		lastLoginTime:          lastLoginTime,
		autoTokenRefresh:       autoTokenRefresh,
		mqttServerName:         mqttServerName,
		mqttClientId:           mqttClientId,
		mqttServerPort:         mqttServerPort,
		mqttServerTls:          mqttServerTls,
		mqttServerTlsValidaton: mqttServerTlsValidaton,
		mqttBaseTopic:          mqttBaseTopic,
		mqttDeviceName:         mqttDeviceName,
		mqttUserName:           mqttUserName,
		mqttPassword:           mqttPassword,
		mqttTelePeriod:         mqttTelePeriod,
		mqttTelePeriodFast:     mqttTelePeriodFast,
		devicePorts:            devicePorts,
		log:                    log,
		requestFastUpdate:      time.UnixMicro(0), // initial value must be in the past
		doorStatusSupported:    doorStatusSupported,
		healthServerAddr:       healthServerAddr,
		startTime:              time.Now(),
	}

	return ha, nil
}

func (ha *HomeAssistanceMqttClient) homeAssistantStatusMessagePubHandler(client mqtt.Client, msg mqtt.Message) {
	ha.log.Debugf("Received HA status message: %s from topic: %s", msg.Payload(), msg.Topic())
	// must not block
}

func (ha *HomeAssistanceMqttClient) homeAssistantSetPossitionMessagePubHandler(client mqtt.Client, msg mqtt.Message) {
	ha.log.Debugf("Received set position message: %s from topic: %s", msg.Payload(), msg.Topic())

	// Pattern breakdown:
	// .+/cmnd/      -> matches any prefix ending with /cmnd/
	// ([0-9]+)      -> capturing group for one or more digits (the ID)
	// /position$    -> matches the fixed suffix /position at the end of the string
	re := regexp.MustCompile(`.+/cmnd/([0-9]+)/position$`)
	devicePortString := re.FindStringSubmatch(msg.Topic())[1]
	devicePortInt, err := strconv.Atoi(devicePortString) // extract device port from topic
	if err != nil {
		ha.log.Errorf("failed to parse device port. %v", err)
		return
	}
	devicePort, err := utils.SafeLen(devicePortInt)
	if err != nil {
		cli.Log.Fatalf("too big devicePort value. %v", err)
		os.Exit(2)
	}
	command := string(msg.Payload())

	switch command {
	case "CLOSE":
		err := ha.closeDoor(devicePort)
		if err != nil {
			ha.log.Errorf("failed to close door. %v", err)
		}
	case "OPEN":
		err := ha.openDoor(devicePort)
		if err != nil {
			ha.log.Errorf("failed to open door. %v", err)
		}
	case "STOP":
		err := ha.stopDoor(devicePort)
		if err != nil {
			ha.log.Errorf("failed to stop door. %v", err)
		}
	case "PRESS":
		err := ha.impuls(devicePort)
		if err != nil {
			ha.log.Errorf("failed to do impuls. %v", err)
		}
	}
}

func (ha *HomeAssistanceMqttClient) connectHandler(client mqtt.Client) {
	ha.log.Infof("Connected to MQTT broker")

	// Subscribe to home assistant's status topic (get notification when HA restarts)
	ha.mqttClient.Subscribe(HomeAssistantStatusTopic, 0, ha.homeAssistantStatusMessagePubHandler)

	err := ha.subscribePositionTopicsForAllDevicePorts()
	if err != nil {
		ha.log.Errorf("failed to subscribe position topic. %v", err)
	}

	err = ha.PublishDiscoveryMessageForAllDevicePorts()
	if err != nil {
		ha.log.Errorf("failed to publish discovery messages. %v", err)
	}

	err = ha.PublishAvailabilityMessageForAllDevicePorts(true)
	if err != nil {
		ha.log.Errorf("failed to publish availability messages (online). %v", err)
	}
}

func (ha *HomeAssistanceMqttClient) connectLostHandler(client mqtt.Client, err error) {
	ha.log.Errorf("Connect lost: %v", err)
}

func (ha *HomeAssistanceMqttClient) Start() error {
	var (
		messagePubHandler mqtt.MessageHandler = func(client mqtt.Client, msg mqtt.Message) {
			ha.log.Debugf("Received message: %s from topic: %s", msg.Payload(), msg.Topic())
		}
	)

	opts := mqtt.NewClientOptions()

	protocol := "tcp"
	if ha.mqttServerTls {
		protocol = "tls"
	}
	brokerUrl := fmt.Sprintf("%s://%s:%d", protocol, ha.mqttServerName, ha.mqttServerPort)
	ha.log.Debugf("MQTT Broker url: %s", brokerUrl)
	opts.AddBroker(brokerUrl)

	opts.SetClientID(ha.mqttClientId)
	opts.SetUsername(ha.mqttUserName)
	opts.SetPassword(ha.mqttPassword)
	opts.SetDefaultPublishHandler(messagePubHandler)
	opts.OnConnect = ha.connectHandler // subscribe topics when connected to the broker
	opts.OnConnectionLost = ha.connectLostHandler
	tlsConfig := ha.newTlsConfig()
	opts.SetTLSConfig(tlsConfig)
	opts.SetAutoReconnect(true)

	// Configure offline availability messages
	for _, devicePort := range ha.devicePorts {
		opts.SetWill(ha.getAvailabilityTopic(devicePort), ha.getAvabilityMessage(false), qosAtLeastOnce, true)
	}

	ha.mqttClient = mqtt.NewClient(opts)
	mqttToken := ha.mqttClient.Connect()
	if mqttToken.Wait() && mqttToken.Error() != nil {
		log.Fatalf("Failed to connect MQTT server. %v", mqttToken.Error())
	}
	defer func() {
		ha.log.Debugf("Disconnecting from MQTT server")

		err := ha.PublishAvailabilityMessageForAllDevicePorts(false)
		if err != nil {
			ha.log.Errorf("failed to publish availability messages (offline). %v", err)
		}

		ha.mqttClient.Disconnect(250)

		ha.log.Infof("Disconnected from MQTT server")

		/*
			// TODO does this logout section make sense in this environment? I mean, generally, yes definitely, but with this buggy gateway hardware?
			err = ha.LogoutBisecur()
			if err != nil {
				ha.log.Errorf("Error logging out of bisecur")
			} else {
				ha.log.Infof("Logged out of bisecur")
			}
		*/
	}()

	// Start REST health check server
	if err := ha.StartRestServer(); err != nil {
		return fmt.Errorf("failed to start REST server: %w", err)
	}
	defer ha.StopRestServer()

	//mockDoor.StartTicker()

	if ha.mqttTelePeriod < MinTelePeriod { // ensure minimum tele period to avoid flooding the Hormann gateway
		ha.mqttTelePeriod = MinTelePeriod
		ha.log.Warnf("Tele period is too small. Set to %v", ha.mqttTelePeriod)
	}

	if ha.mqttTelePeriodFast < MinTelePeriod { // ensure minimum tele period to avoid flooding the Hormann gateway
		ha.mqttTelePeriodFast = MinTelePeriod
		ha.log.Warnf("Tele period when door might be moving is too small. Set to %v", ha.mqttTelePeriodFast)
	}

	// Initial door status check so health and MQTT status are available immediately
	if ha.doorStatusSupported {
		for _, devicePort := range ha.devicePorts {
			if err := ha.doorStatus(devicePort); err != nil {
				ha.log.Warnf("initial door status check failed for port %d: %v", devicePort, err)
			}
		}
	}

	ticker := time.NewTicker(ha.mqttTelePeriod)
	tickerFast := time.NewTicker(ha.mqttTelePeriodFast)

out:
	for {
		select {
		case <-ha.ctx.Done():
			ha.log.Debug("Exiting HA instance")
			break out
		case <-ticker.C:
			if ha.doorStatusSupported {
				for _, devicePort := range ha.devicePorts {
					err := ha.doorStatus(devicePort)
					if err != nil {
						ha.log.Errorf("failed to publish current door status. %v", err)
						continue
					}
				}
			} else {
				ha.log.Debug("Status request skipped due to disable periodic requests.")
			}
		case <-tickerFast.C:
			if !ha.requestFastDootStatus() {
				continue
			}

			if ha.doorStatusSupported {
				for _, devicePort := range ha.devicePorts {
					err := ha.doorStatus(devicePort)
					if err != nil {
						ha.log.Errorf("failed to publish current door status. %v", err)
						continue
					}
				}
			} else {
				ha.log.Debug("Status request skipped due to disable periodic requests.")
			}
		}
	}

	return nil
}

func (ha *HomeAssistanceMqttClient) setRequestFastDootStatus() {
	ha.requestFastUpdate = time.Now().Add(15 * time.Second) // request fast update for 15 seconds
}

func (ha *HomeAssistanceMqttClient) requestFastDootStatus() bool {
	return ha.requestFastUpdate.After(time.Now()) // check if fast update timeout is still not reached
}

func (ha *HomeAssistanceMqttClient) doorStatus(devicePort byte) error {
	ha.log.Tracef("Publish current door status")

	startTs := time.Now()
	direction, position, err := ha.getDoorStatus(devicePort)
	endTs := time.Now()
	ha.log.Debugf("Get door status took %v", endTs.Sub(startTs))
	if err != nil {
		ha.RecordGatewayError(err)
		return fmt.Errorf("failed to get door status. %v", err)
	}
	ha.RecordGatewaySuccess()

	// Check if door is in motion
	if direction == utils.OPENING || direction == utils.CLOSING {
		// Maintain an increased status report frequency while the door is in motion, regardless of the trigger source.
		ha.setRequestFastDootStatus()
	}

	state := utils.UNKNOWN
	if position == 0 {
		state = utils.CLOSED
	} else if position > 0 {
		state = utils.OPEN
	}

	err = ha.PublishCurrentDoorStatus(position, direction, state, devicePort)
	if err != nil {
		return fmt.Errorf("failed to publish current door status. %v", err)
	}

	return nil
}

func (ha *HomeAssistanceMqttClient) PublishCurrentDoorStatus(position int, direction string, state string, devicePort byte) error {
	mqttToken := ha.mqttClient.Publish(ha.getGetStateTopicName(devicePort), qosAtLeastOnce, false, state)
	if mqttToken.Wait() && mqttToken.Error() != nil {
		return fmt.Errorf("failed to publish discovery message. %v", mqttToken.Error())
	}

	mqttToken = ha.mqttClient.Publish(ha.getPositionTopicName(devicePort), qosAtLeastOnce, false, fmt.Sprintf("%d", position))
	if mqttToken.Wait() && mqttToken.Error() != nil {
		return fmt.Errorf("failed to publish discovery message. %v", mqttToken.Error())
	}

	mqttToken = ha.mqttClient.Publish(ha.getDirectionTopicName(devicePort), qosAtLeastOnce, false, direction)
	if mqttToken.Wait() && mqttToken.Error() != nil {
		return fmt.Errorf("failed to publish discovery message. %v", mqttToken.Error())
	}

	ha.log.Debugf("Published current door status: position=%d, direction=%s, state=%s", position, direction, state)

	return nil
}

func (ha *HomeAssistanceMqttClient) PublishAvailabilityMessageForAllDevicePorts(online bool) error {
	var err error = nil

	for _, devicePort := range ha.devicePorts {
		err = ha.PublishAvailabilityMessage(online, devicePort)
		if err != nil {
			ha.log.Errorf("failed to publish availability message. devicePort: %d (online: %v). %v", devicePort, online, err)
		}
	}

	return err
}

func (ha *HomeAssistanceMqttClient) PublishAvailabilityMessage(online bool, devicePort byte) error {
	var message string

	if online {
		message = utils.ONLINE
	} else {
		message = utils.OFFLINE
	}

	mqttToken := ha.mqttClient.Publish(ha.getAvailabilityTopic(devicePort), qosAtLeastOnce, true, message)
	if mqttToken.Wait() && mqttToken.Error() != nil {
		return fmt.Errorf("failed to publish avability message. %v", mqttToken.Error())
	}

	ha.log.Debugf("Published availability message: %s", message)

	return nil
}

func (ha *HomeAssistanceMqttClient) subscribePositionTopicsForAllDevicePorts() error {
	var err error = nil

	for _, devicePort := range ha.devicePorts {
		setPositionTopicName := ha.getSetPositionTopic(devicePort)
		ha.log.Debugf("Subscribing to topic: %s", setPositionTopicName)
		t := ha.mqttClient.Subscribe(setPositionTopicName, 0, ha.homeAssistantSetPossitionMessagePubHandler)
		if t.Error() != nil {
			err = fmt.Errorf("failed to subscribe position topic. Topic: %s. %v", setPositionTopicName, t.Error())
		}
	}

	return err
}

func (ha *HomeAssistanceMqttClient) PublishDiscoveryMessageForAllDevicePorts() error {
	var err error = nil

	for _, devicePort := range ha.devicePorts {
		err = ha.PublishDiscoveryMessage(devicePort)
		if err != nil {
			ha.log.Errorf("failed to publish discovery message. devicePort: %d. %v", devicePort, err)
		}
	}

	return err
}

func (ha *HomeAssistanceMqttClient) PublishDiscoveryMessage(devicePort byte) error {
	discoveryMsg, err := ha.getDiscoveryMessage(devicePort)
	if err != nil {
		return fmt.Errorf("failed to generate discovery message. %v", err)
	}

	mqttToken := ha.mqttClient.Publish(ha.getDiscoveryTopic(devicePort), qosAtLeastOnce, true, discoveryMsg)
	if mqttToken.Wait() && mqttToken.Error() != nil {
		return fmt.Errorf("failed to publish discovery message. %v", mqttToken.Error())
	}

	ha.log.Debugf("Published discovery message: %s", discoveryMsg)

	return nil
}

func (ha *HomeAssistanceMqttClient) newTlsConfig() *tls.Config {
	// https://dev.to/emqx/how-to-use-mqtt-in-golang-2oek

	certpool := x509.NewCertPool()
	/*
		ca, err := ioutil.ReadFile("ca.pem")
		if err != nil {
			log.Fatalln(err.Error())
		}
		certpool.AppendCertsFromPEM(ca)
		// Import client certificate/key pair
		clientKeyPair, err := tls.LoadX509KeyPair("client-crt.pem", "client-key.pem")
		if err != nil {
			panic(err)
		}
	*/

	return &tls.Config{
		RootCAs:            certpool,
		ClientAuth:         tls.NoClientCert,
		ClientCAs:          nil,
		InsecureSkipVerify: ha.mqttServerTlsValidaton, // #nosec #G402
		//Certificates:       []tls.Certificate{clientKeyPair},
	}
}

func (ha *HomeAssistanceMqttClient) GetToken() uint32 {
	return ha.token
}

func (ha *HomeAssistanceMqttClient) GetLastLoginTime() time.Time {
	return ha.lastLoginTime
}
