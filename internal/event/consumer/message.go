package consumer

import "sync"

type Message struct {
	EventName string
	Payload   []byte
	Metadata  map[string]string

	// ACK/NACK 콜백 함수 (선택적)
	// 리더 구현체에서 설정하며, 런타임에서 처리 결과에 따라 호출
	ack  func() error
	nack func() error

	// settleOnce는 같은 전달에 대한 확인이 정확히 한 번만 제출되도록 보장합니다.
	// 런타임은 처리 결과에 따라 Ack 또는 Nack 중 하나만 호출하지만,
	// 방어적으로 메시지 수준에서도 중복/교차 확인을 막습니다.
	settleOnce sync.Once
	settleErr  error
}

// Ack는 메시지 처리 성공을 메시지 브로커에 알립니다.
// 첫 호출의 결과를 그대로 반환하며, 이후 호출에서는 콜백을 다시 실행하지 않습니다.
func (m *Message) Ack() error {
	if m.ack == nil {
		return nil
	}
	m.settleOnce.Do(func() { m.settleErr = m.ack() })
	return m.settleErr
}

// Nack는 메시지 처리 실패를 메시지 브로커에 알립니다.
// Ack와 Nack는 같은 settleOnce를 공유하므로 한쪽이 먼저 성공/실패를 제출하면
// 다른 쪽은 콜백을 다시 호출하지 않고 첫 결과를 반환합니다.
func (m *Message) Nack() error {
	if m.nack == nil {
		return nil
	}
	m.settleOnce.Do(func() { m.settleErr = m.nack() })
	return m.settleErr
}

// SetAckHandler는 ACK 콜백 함수를 설정합니다(리더 구현체용).
func (m *Message) SetAckHandler(ack func() error) {
	m.ack = ack
}

// SetNackHandler는 NACK 콜백 함수를 설정합니다(리더 구현체용).
func (m *Message) SetNackHandler(nack func() error) {
	m.nack = nack
}
