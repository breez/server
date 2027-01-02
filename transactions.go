package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"time"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/gomodule/redigo/redis"
	"github.com/lightningnetwork/lnd/lnrpc"
	"golang.org/x/sync/singleflight"
)

const (
	receivePaymentType            = "receivePayment"
	channelOpenedType             = "channelOpened"
	transactionNotificationExpiry = 3600 * 6
)

var (
	txGroup           singleflight.Group
	notificationTypes = map[string]map[string]string{
		receivePaymentType: map[string]string{
			"title": "Receive Payment",
			"body":  "You are now ready to receive payments using Breez. Open to continue with a previously shared payment link.",
		},
		channelOpenedType: map[string]string{
			"title": "Breez",
			"body":  "You can now use Breez to send and receive Bitcoin payments!",
		},
	}
)

func handlePastTransactions(ctx context.Context, c lnrpc.LightningClient) error {
	transactionDetails, err := c.GetTransactions(ctx, &lnrpc.GetTransactionsRequest{})
	if err != nil {
		log.Println("handlePastTransactions error:", err)
		return err
	}
	for _, t := range transactionDetails.Transactions {
		key := t.TxHash
		if t.NumConfirmations == 0 {
			key = key + "-unconfirmed"
		} else {
			key = key + "-confirmed"
		}
		_, err, _ = txGroup.Do(key, func() (interface{}, error) {
			err := handleTransaction(t)
			return nil, err
		})
		if err != nil {
			log.Println("handleTransaction error:", err)
		}
	}
	return nil
}

func subscribeTransactions(ctx context.Context, c lnrpc.LightningClient) {
	for {
		log.Println("new subscribe")
		err := subscribeTransactionsOnce(ctx, c)
		if err != nil {
			log.Println("subscribeTransactions:", err)
		}
		time.Sleep(5 * time.Second)
	}
}

func destAddresses(tx *lnrpc.Transaction) ([]string, error) {
	if len(tx.DestAddresses) > 0 {
		return tx.DestAddresses, nil
	}
	if tx.RawTxHex == "" {
		return nil, nil
	}
	rawTx, err := hex.DecodeString(tx.RawTxHex)
	if err != nil {
		return nil, err
	}
	wireTx := &wire.MsgTx{}
	txReader := bytes.NewReader(rawTx)

	if err := wireTx.Deserialize(txReader); err != nil {
		return nil, err
	}
	var destAddresses []address.Address
	chainParams := &chaincfg.MainNetParams
	for _, txOut := range wireTx.TxOut {
		_, outAddresses, _, err :=
			txscript.ExtractPkScriptAddrs(txOut.PkScript, chainParams)
		if err != nil {
			return nil, err
		}

		destAddresses = append(destAddresses, outAddresses...)
	}

	dest := make([]string, 0, len(destAddresses))
	for _, destAddress := range destAddresses {
		dest = append(dest, destAddress.EncodeAddress())
	}
	return dest, nil
}

func subscribeTransactionsOnce(ctx context.Context, c lnrpc.LightningClient) error {
	transactionStream, err := c.SubscribeTransactions(ctx, &lnrpc.GetTransactionsRequest{})
	if err != nil {
		log.Println("SubscribeTransactions:", err)
		return err
	}
	for {
		log.Println("new Recv call")
		t, err := transactionStream.Recv()
		if err == io.EOF {
			log.Println("Stream stopped. Need to re-registser")
			break
		}
		if err != nil {
			log.Printf("Error in stream: %v", err)
			return err
		}
		//log.Printf("t:%#v", t)
		t.DestAddresses, err = destAddresses(t)
		if err != nil {
			log.Printf("transactionStream - Error in destAddresses: %v", err)
		}
		key := t.TxHash
		if t.NumConfirmations == 0 {
			key = key + "-unconfirmed"
		} else {
			key = key + "-confirmed"
		}
		_, err, _ = txGroup.Do(key, func() (interface{}, error) {
			err := handleTransaction(t)
			return nil, err
		})
		if err != nil {
			log.Println("handleTransaction error:", err)
		}
	}
	return nil
}

func handleTransaction(tx *lnrpc.Transaction) error {
	return handleTransactionNotifications(tx)
}

func registerTransacionConfirmation(txID, token, notifyType string) error {
	redisConn := redisPool.Get()
	defer redisConn.Close()
	registrationKey := fmt.Sprintf("tx-notify-%v", txID)
	registrationData := map[string]string{"token": token, "type": notifyType}
	marshalled, err := json.Marshal(registrationData)
	if err != nil {
		return err
	}
	_, err = redisConn.Do("SADD", registrationKey, string(marshalled))
	if err != nil {
		return err
	}
	err = setKeyExpiration(registrationKey, transactionNotificationExpiry)
	return err
}

func handleTransactionNotifications(tx *lnrpc.Transaction) error {
	if tx.NumConfirmations == 0 {
		return nil
	}

	registrationKey := fmt.Sprintf("tx-notify-%v", tx.TxHash)
	redisConn := redisPool.Get()
	defer redisConn.Close()
	for {
		registrations, err := redis.Strings(redisConn.Do("SPOP", registrationKey, 10))
		if err != nil {
			return err
		}

		for _, r := range registrations {
			var regData map[string]string
			if err = json.Unmarshal([]byte(r), &regData); err != nil {
				log.Printf("Failed to decode json registration %v", r)
				continue
			}
			notificationType := regData["type"]
			notificationToken := regData["token"]
			go func() {
				err := notifyAlertMessage(
					notificationTypes[notificationType]["title"],
					notificationTypes[notificationType]["body"],
					map[string]string{}, notificationToken)

				if err != nil {
					log.Printf("Error sending transaction confirmation %v", err)
				}
			}()
		}

		if len(registrations) < 10 {
			break
		}
	}
	return nil
}
