package asr

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"runtime/debug"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"

	"github.com/tencentcloud/tencentcloud-speech-sdk-go/common"
)

// SpeechRecognitionListener User must impletement it. Get recognition result
type SpeechRecognitionListener interface {
	OnRecognitionStart(*SpeechRecognitionResponse)
	OnSentenceBegin(*SpeechRecognitionResponse)
	OnRecognitionResultChange(*SpeechRecognitionResponse)
	OnSentenceEnd(*SpeechRecognitionResponse)
	OnRecognitionComplete(*SpeechRecognitionResponse)
	OnFail(*SpeechRecognitionResponse, error)
}

// SpeechRecognitionResponse is the reponse of asr service
type SpeechRecognitionResponse struct {
	Code      int                             `json:"code"`
	Message   string                          `json:"message"`
	VoiceID   string                          `json:"voice_id,omitempty"`
	MessageID string                          `json:"message_id,omitempty"`
	Final     uint32                          `json:"final,omitempty"`
	Result    SpeechRecognitionResponseResult `json:"result,omitempty"`
}

// SpeechRecognitionResponseResult SpeechRecognitionResponseResult
type SpeechRecognitionResponseResult struct {
	SliceType    uint32                                `json:"slice_type"`
	Index        int                                   `json:"index"`
	StartTime    uint32                                `json:"start_time"`
	EndTime      uint32                                `json:"end_time"`
	VoiceTextStr string                                `json:"voice_text_str"`
	WordSize     uint32                                `json:"word_size"`
	WordList     []SpeechRecognitionResponseResultWord `json:"word_list"`
}

// SpeechRecognitionResponseResultWord SpeechRecognitionResponseResultWord
type SpeechRecognitionResponseResultWord struct {
	Word       string `json:"word"`
	StartTime  uint32 `json:"start_time"`
	EndTime    uint32 `json:"end_time"`
	StableFlag uint32 `json:"stable_flag"`
}

// ContextPrompt 上下文提示结构
type ContextPrompt struct {
	ContextType string        `json:"context_type"`
	HotwordList string        `json:"hotword_list"`
	Prompt      []PromptItem  `json:"prompt"`
	Dialog        []DialogTurn    `json:"dialog,omitempty"`
}

// DialogTurn
type DialogTurn struct {
	Question *string `json:"question" valid:"required"`
	Answer   *string `json:"answer" valid:"required"`
}

// PromptItem 提示项结构
type PromptItem struct {
	ContextType string          `json:"context_type"`
	ContextData []ContextDataItem `json:"context_data"`
}

// ContextDataItem 上下文数据项结构
type ContextDataItem struct {
	Text string `json:"text"`
}

// AudioFormat type
const (
	AudioFormatPCM   = 1
	AudioFormatSpeex = 4
	AudioFormatSilk  = 6
	AudioFormatMp3   = 8
	AudioFormatOpus  = 10
	AudioFormatWav   = 12
	AudioFormatM4A   = 14
	AudioFormatAAC   = 16
)

// SpeechRecognizer is the entry for ASR service
type SpeechRecognizer struct {
	//request params
	AppID             string
	EngineModelType   string
	VoiceFormat       int
	NeedVad           int
	HotwordId         string
	HotwordList       string
	CustomizationId   string
	FilterDirty       int
	FilterModal       int
	FilterPunc        int
	ConvertNumMode    int
	WordInfo          int
	VadSilenceTime    int
	ReinforceHotword  int
	NoiseThreshold    float64
	FilterEmptyResult int
	MaxSpeakTime      int
	ReplaceTextId     string
	ChatVadEnable     int
	Domain            int
	InputSampleRate   int

	// ExtraParams 扩展参数：用于支持隐藏参数或后续新增参数，无需升级 SDK。
	// 这里的 key/value 会以 query string 形式拼接到 ws URL 上，并参与签名计算。
	// 同名 key 会覆盖 SDK 默认填充的字段（如 voice_format、word_info 等），
	// 这是为隐藏参数的"覆盖默认值"场景刻意保留的能力。
	ExtraParams map[string]string

	Credential *common.Credential
	//listener
	listener SpeechRecognitionListener
	//uuid for voice
	VoiceID string

	//for proxy
	ProxyURL string

	//for websocet connection
	conn *websocket.Conn

	//send data channel
	dataChan chan []byte
	//for listener get response message
	eventChan chan speechRecognitionEvent

	//used in stop function, waiting for stop all goroutines
	sendEnd    chan int
	receiveEnd chan int
	eventEnd   chan int

	mutex      sync.Mutex
	writeMutex sync.Mutex
	started    bool
	// closed 表示该实例已被 Stop 过，进入终止态后不允许再次 Start。
	// 这个 SDK 的设计是每个实例对应一次 ws 会话，复用实例需要新建。
	closed bool
	// errOnce 用于保证 OnFail 回调只触发一次。
	// 网络断开时 send/receive 会并发报错，没有 Once 会造成同一错误被回调多次。
	errOnce sync.Once
}

const (
	defaultVoiceFormat       = 1
	defaultNeedVad           = 1
	defaultWordInfo          = 0
	defaultFilterDirty       = 0
	defaultFilterModal       = 0
	defaultFilterPunc        = 0
	defaultConvertNumMode    = 1
	defaultReinforceHotword  = 0
	defaultFilterEmptyResult = 1
	defaultMaxSpeakTime      = 0

	protocol = "wss"
	host     = "asr.cloud.tencent.com"
	path     = ""
)

const (
	eventTypeRecognitionStart        = 0
	eventTypeSentenceBegin           = 1
	eventTypeRecognitionResultChange = 2
	eventTypeSentenceEnd             = 3
	eventTypeRecognitionComplete     = 4
	eventTypeFail                    = 5
)

type eventType int

type speechRecognitionEvent struct {
	t   eventType
	r   *SpeechRecognitionResponse
	err error
}

// NewSpeechRecognizer creates instance of SpeechRecognizer
func NewSpeechRecognizer(appID string, credential *common.Credential, engineModelType string,
	listener SpeechRecognitionListener) *SpeechRecognizer {

	reco := &SpeechRecognizer{
		AppID:             appID,
		Credential:        credential,
		EngineModelType:   engineModelType,
		VoiceFormat:       defaultVoiceFormat,
		NeedVad:           defaultNeedVad,
		FilterDirty:       defaultFilterDirty,
		FilterModal:       defaultFilterModal,
		FilterPunc:        defaultFilterPunc,
		ConvertNumMode:    defaultConvertNumMode,
		WordInfo:          defaultWordInfo,
		ReinforceHotword:  defaultReinforceHotword,
		FilterEmptyResult: defaultFilterEmptyResult,
		MaxSpeakTime:      defaultMaxSpeakTime,

		dataChan:  make(chan []byte, 6400),
		eventChan: make(chan speechRecognitionEvent, 10),

		sendEnd:    make(chan int),
		receiveEnd: make(chan int),
		eventEnd:   make(chan int),

		listener: listener,
		started:  false,
	}
	return reco
}

// Start connects to server and start a recognition session
func (recognizer *SpeechRecognizer) Start() error {
	recognizer.mutex.Lock()
	defer recognizer.mutex.Unlock()

	if recognizer.closed {
		return fmt.Errorf("recognizer has been stopped, please create a new instance")
	}
	if recognizer.started {
		return fmt.Errorf("recognizer is already started")
	}
	if recognizer.VoiceID == "" {
		voiceID := uuid.New().String()
		recognizer.VoiceID = voiceID
	}
	serverURL := recognizer.buildURL(recognizer.VoiceID)
	signature := recognizer.genSignature(serverURL)

	dialer := websocket.Dialer{}
	if len(recognizer.ProxyURL) > 0 {
		proxyURL, _ := url.Parse(recognizer.ProxyURL)
		dialer.Proxy = http.ProxyURL(proxyURL)
	}

	header := http.Header(make(map[string][]string))
	urlStr := fmt.Sprintf("%s://%s&signature=%s", protocol, serverURL, url.QueryEscape(signature))
	conn, _, err := dialer.Dial(urlStr, header)
	if err != nil {
		return fmt.Errorf("voice_id: %s, error: %s", recognizer.VoiceID, err.Error())
	}
	_, data, err := conn.ReadMessage()
	if err != nil {
		conn.Close()
		return fmt.Errorf("voice_id: %s, error: %s", recognizer.VoiceID, err.Error())
	}
	msg := SpeechRecognitionResponse{}
	err = json.Unmarshal(data, &msg)
	if err != nil {
		conn.Close()
		return fmt.Errorf("voice_id: %s, error: %s", recognizer.VoiceID, err.Error())
	}
	if msg.Code != 0 {
		conn.Close()
		return fmt.Errorf("voice_id: %s, code: %d, message: %s",
			recognizer.VoiceID, msg.Code, msg.Message)
	}

	recognizer.conn = conn
	go recognizer.send()
	go recognizer.receive()
	go recognizer.eventDispatch()
	recognizer.started = true

	recognizer.eventChan <- speechRecognitionEvent{
		t: eventTypeRecognitionStart,
		r: newSpeechRecognitionResponse(0, "sucess", recognizer.VoiceID,
			fmt.Sprintf("%s-RecognitionStart", recognizer.VoiceID), 0),
		err: nil,
	}
	return nil
}

// Write : write data in channel
func (recognizer *SpeechRecognizer) Write(data []byte) error {
	recognizer.mutex.Lock()
	defer recognizer.mutex.Unlock()
	if !recognizer.started {
		return fmt.Errorf("recognizer not running")
	}

	recognizer.dataChan <- data
	return nil
}

// WriteContent : send ContextPrompt to server using websocket TextMessage
func (recognizer *SpeechRecognizer) WriteContent(contextPrompt *ContextPrompt) error {
	if contextPrompt == nil || contextPrompt.ContextType != "context" {
		return fmt.Errorf("invalid context prompt: nil or context_type is not context")
	}
	recognizer.mutex.Lock()
	defer recognizer.mutex.Unlock()
	if !recognizer.started {
		return fmt.Errorf("recognizer not running")
	}

	if recognizer.conn == nil {
		return fmt.Errorf("websocket connection is not established")
	}

	// 将 ContextPrompt 结构体序列化为 JSON
	jsonData, err := json.Marshal(contextPrompt)
	if err != nil {
		return fmt.Errorf("voice_id: %s, marshal error: %s", recognizer.VoiceID, err.Error())
	}

	// 使用 websocket.TextMessage 发送 JSON 数据
	err = recognizer.writeMessage(websocket.TextMessage, jsonData)
	if err != nil {
		return fmt.Errorf("voice_id: %s, send error: %s", recognizer.VoiceID, err.Error())
	}

	return nil
}

// writeMessage serializes all writes to the underlying websocket connection.
func (recognizer *SpeechRecognizer) writeMessage(messageType int, data []byte) error {
	recognizer.writeMutex.Lock()
	defer recognizer.writeMutex.Unlock()
	return recognizer.conn.WriteMessage(messageType, data)
}

// Stop wait for the recognition process to complete
func (recognizer *SpeechRecognizer) Stop() error {
	err := recognizer.stopInternal()
	if err != nil {
		return err
	}
	return nil
}

func (recognizer *SpeechRecognizer) stopInternal() error {
	recognizer.mutex.Lock()
	defer recognizer.mutex.Unlock()
	if !recognizer.started {
		return fmt.Errorf("recognizer is not running")
	}
	close(recognizer.dataChan)
	<-recognizer.receiveEnd
	<-recognizer.sendEnd
	<-recognizer.eventEnd
	recognizer.started = false
	// 置为终止态：禁止再次 Start，避免向已 close 的 channel 发送/重复 close 导致 panic。
	recognizer.closed = true
	return nil
}

func (recognizer *SpeechRecognizer) onError(code int, message string, err error) {
	// 只触发一次：避免 send/receive 同时报错导致 OnFail 被回调多次。
	recognizer.errOnce.Do(func() {
		if !recognizer.started {
			return
		}
		recognizer.listener.OnFail(newSpeechRecognitionResponse(code, message, recognizer.VoiceID,
			fmt.Sprintf("%s-Error", recognizer.VoiceID), 0), err)
		go recognizer.stopInternal()
	})
}

func (recognizer *SpeechRecognizer) send() {
	// handle panic
	defer close(recognizer.sendEnd)
	defer recognizer.genRecoverFunc()()
	//send data
	for data := range recognizer.dataChan {
		if err := recognizer.writeMessage(websocket.BinaryMessage, data); err != nil {
			recognizer.onError(-1, "send error", fmt.Errorf("voice_id: %s, error: %s",
				recognizer.VoiceID, err.Error()))
			return
		}
	}
	//send stop msg
	if err := recognizer.writeMessage(websocket.TextMessage, []byte("{\"type\":\"end\"}")); err != nil {
		recognizer.onError(-1, "send error", fmt.Errorf("voice_id: %s, error: %s",
			recognizer.VoiceID, err.Error()))
	}
}

func (recognizer *SpeechRecognizer) eventDispatch() {
	// handle panic
	defer close(recognizer.eventEnd)
	defer recognizer.genRecoverFunc()()
	for e := range recognizer.eventChan {
		switch e.t {
		case eventTypeRecognitionStart:
			recognizer.listener.OnRecognitionStart(e.r)
		case eventTypeSentenceBegin:
			recognizer.listener.OnSentenceBegin(e.r)
		case eventTypeRecognitionResultChange:
			recognizer.listener.OnRecognitionResultChange(e.r)
		case eventTypeSentenceEnd:
			recognizer.listener.OnSentenceEnd(e.r)
		case eventTypeRecognitionComplete:
			recognizer.listener.OnRecognitionComplete(e.r)
		case eventTypeFail:
			recognizer.listener.OnFail(e.r, e.err)
		}
	}
}

func (recognizer *SpeechRecognizer) receive() {
	// handle panic
	defer close(recognizer.receiveEnd)
	defer close(recognizer.eventChan)
	defer recognizer.genRecoverFunc()()
	index := -1
	for {
		_, data, err := recognizer.conn.ReadMessage()
		if err != nil {
			recognizer.onError(-1, "receive error", fmt.Errorf("voice_id: %s, error: %s", recognizer.VoiceID, err.Error()))
			break
		}

		//fmt.Printf("%s", data)
		msg := SpeechRecognitionResponse{}
		err = json.Unmarshal(data, &msg)
		if err != nil {
			recognizer.onError(-1, "receive error",
				fmt.Errorf("voice_id: %s, error: %s",
					recognizer.VoiceID, err.Error()))
			break
		}
		if msg.Code != 0 {
			recognizer.onError(msg.Code, msg.Message,
				fmt.Errorf("VoiceID: %s, error code %d, message: %s",
					recognizer.VoiceID, msg.Code, msg.Message))
			break
		}

		if msg.Final == 1 {
			recognizer.eventChan <- speechRecognitionEvent{
				t:   eventTypeRecognitionComplete,
				r:   &msg,
				err: nil,
			}
			break
		}

		beginOrEnd := false
		if msg.Result.Index != index || msg.Result.SliceType == 0 {
			index = msg.Result.Index
			recognizer.eventChan <- speechRecognitionEvent{
				t:   eventTypeSentenceBegin,
				r:   &msg,
				err: nil,
			}
			beginOrEnd = true
		}
		if msg.Result.SliceType == 2 {
			recognizer.eventChan <- speechRecognitionEvent{
				t:   eventTypeSentenceEnd,
				r:   &msg,
				err: nil,
			}
			beginOrEnd = true
		}
		if !beginOrEnd {
			recognizer.eventChan <- speechRecognitionEvent{
				t:   eventTypeRecognitionResultChange,
				r:   &msg,
				err: nil,
			}
		}
	}
}

func (recognizer *SpeechRecognizer) buildURL(voiceID string) string {
	var queryMap = make(map[string]string)
	queryMap["secretid"] = recognizer.Credential.SecretId
	var timestamp = time.Now().Unix()
	var timestampStr = strconv.FormatInt(timestamp, 10)
	queryMap["timestamp"] = timestampStr
	queryMap["expired"] = strconv.FormatInt(timestamp+24*60*60, 10)
	queryMap["nonce"] = timestampStr

	//params
	queryMap["engine_model_type"] = recognizer.EngineModelType
	queryMap["voice_id"] = voiceID
	queryMap["voice_format"] = strconv.FormatInt(int64(recognizer.VoiceFormat), 10)
	queryMap["needvad"] = strconv.FormatInt(int64(recognizer.NeedVad), 10)
	if recognizer.HotwordId != "" {
		queryMap["hotword_id"] = recognizer.HotwordId
	}
	if recognizer.HotwordList != "" {
		queryMap["hotword_list"] = recognizer.HotwordList
	}
	if recognizer.CustomizationId != "" {
		queryMap["customization_id"] = recognizer.CustomizationId
	}

	if recognizer.ReplaceTextId != "" {
		queryMap["replace_text_id"] = recognizer.ReplaceTextId
	}

	queryMap["filter_dirty"] = strconv.FormatInt(int64(recognizer.FilterDirty), 10)
	queryMap["filter_modal"] = strconv.FormatInt(int64(recognizer.FilterModal), 10)
	queryMap["filter_punc"] = strconv.FormatInt(int64(recognizer.FilterPunc), 10)
	queryMap["filter_empty_result"] = strconv.FormatInt(int64(recognizer.FilterEmptyResult), 10)
	queryMap["convert_num_mode"] = strconv.FormatInt(int64(recognizer.ConvertNumMode), 10)
	queryMap["word_info"] = strconv.FormatInt(int64(recognizer.WordInfo), 10)
	queryMap["reinforce_hotword"] = strconv.FormatInt(int64(recognizer.ReinforceHotword), 10)
	queryMap["max_speak_time"] = strconv.FormatInt(int64(recognizer.MaxSpeakTime), 10)
	if recognizer.VadSilenceTime > 0 {
		queryMap["vad_silence_time"] = strconv.FormatInt(int64(recognizer.VadSilenceTime), 10)
	}
	if recognizer.NoiseThreshold != 0 {
		queryMap["noise_threshold"] = strconv.FormatFloat(recognizer.NoiseThreshold, 'f', 3, 64)
	}
	if recognizer.ChatVadEnable > 0 {
		queryMap["chat_vad_enable"] = strconv.FormatInt(int64(recognizer.ChatVadEnable), 10)
	}
	if recognizer.Domain > 0 {
		queryMap["domain"] = strconv.FormatInt(int64(recognizer.Domain), 10)
	}
	if recognizer.InputSampleRate > 0 {
		queryMap["input_sample_rate"] = strconv.FormatInt(int64(recognizer.InputSampleRate), 10)
	}

	// 合并扩展参数：放在最后，允许覆盖 SDK 默认填充的字段；
	// 空 key 直接忽略，避免污染 query 串。
	for k, v := range recognizer.ExtraParams {
		if k == "" {
			continue
		}
		queryMap[k] = v
	}

	var keys []string
	for k := range queryMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var queryStrBuffer bytes.Buffer
	for _, k := range keys {
		queryStrBuffer.WriteString(k)
		queryStrBuffer.WriteString("=")
		queryStrBuffer.WriteString(queryMap[k])
		queryStrBuffer.WriteString("&")
	}

	rs := []rune(queryStrBuffer.String())
	rsLen := len(rs)
	queryStr := string(rs[0 : rsLen-1])

	//gen url
	url := fmt.Sprintf("%s/asr/v2/%s?%s", host, recognizer.AppID, queryStr)
	return url
}

func (recognizer *SpeechRecognizer) genSignature(url string) string {
	hmac := hmac.New(sha1.New, []byte(recognizer.Credential.SecretKey))
	signURL := url
	hmac.Write([]byte(signURL))
	encryptedStr := hmac.Sum([]byte(nil))
	var signature = base64.StdEncoding.EncodeToString(encryptedStr)

	return signature
}

func newSpeechRecognitionResponse(code int, message string, voiceID string,
	messageID string, final uint32) *SpeechRecognitionResponse {
	return &SpeechRecognitionResponse{
		Code:      code,
		Message:   message,
		VoiceID:   voiceID,
		MessageID: messageID,
		Final:     final,
	}
}

func (recognizer *SpeechRecognizer) genRecoverFunc() func() {
	return func() {
		if r := recover(); r != nil {
			var err error
			switch r := r.(type) {
			case error:
				err = r
			default:
				err = fmt.Errorf("%v", r)
			}
			retErr := fmt.Errorf("panic error ocurred! [err: %s] [stack: %s]",
				err.Error(), string(debug.Stack()))
			defer func() { _ = recover() }()
			recognizer.eventChan <- speechRecognitionEvent{
				t: eventTypeFail,
				r: newSpeechRecognitionResponse(-1, "panic error", recognizer.VoiceID,
					fmt.Sprintf("%s-Error", recognizer.VoiceID), 0),
				err: retErr,
			}
		}
	}
}

// SetExtraParam 设置单个扩展参数，便于调用方动态追加隐藏/新增参数。
// 同名 key 会覆盖 SDK 默认填充的字段。
func (recognizer *SpeechRecognizer) SetExtraParam(key, value string) {
	if key == "" {
		return
	}
	if recognizer.ExtraParams == nil {
		recognizer.ExtraParams = make(map[string]string)
	}
	recognizer.ExtraParams[key] = value
}

// SetExtraParams 批量设置扩展参数，会与已有的 ExtraParams 合并（同名覆盖）。
func (recognizer *SpeechRecognizer) SetExtraParams(params map[string]string) {
	if len(params) == 0 {
		return
	}
	if recognizer.ExtraParams == nil {
		recognizer.ExtraParams = make(map[string]string, len(params))
	}
	for k, v := range params {
		if k == "" {
			continue
		}
		recognizer.ExtraParams[k] = v
	}
}
